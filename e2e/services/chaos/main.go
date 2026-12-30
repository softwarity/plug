// chaos is the agent-crash simulator for the mesh e2e clusters, one image for
// all three families: GET :8095/restart-agent restarts the AGENT (a container
// through the mounted docker.sock, or a pod through the Kubernetes API), so the
// resilience cell can
// reproduce "the agent died mid-session" and assert the whole recovery chain -
// keepalive detects the dead transport, the agent's boot-gc restores what was
// parked, the reconnect re-arms -s and re-parks. The reply is sent BEFORE the
// restart fires (async, after a beat): the caller reaches us THROUGH the very
// agent about to die, so a synchronous restart would eat the answer.
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const sock = "/var/run/docker.sock"

// onK8s reports whether we run inside a cluster rather than beside a Docker
// socket. Set for every pod by the kubelet, so it needs no configuration.
func onK8s() bool { return os.Getenv("KUBERNETES_SERVICE_HOST") != "" }

const k8sSA = "/var/run/secrets/kubernetes.io/serviceaccount"

// k8sDo performs one Kubernetes API call with the pod's service-account token.
func k8sDo(method, path string) (int, []byte, error) {
	token, err := os.ReadFile(k8sSA + "/token")
	if err != nil {
		return 0, nil, err
	}
	pool := x509.NewCertPool()
	if ca, cerr := os.ReadFile(k8sSA + "/ca.crt"); cerr == nil {
		pool.AppendCertsFromPEM(ca)
	}
	c := &http.Client{
		Timeout:   20 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}},
	}
	req, err := http.NewRequest(method, "https://kubernetes.default.svc"+path, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+string(token))
	resp, err := c.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, b, nil
}

// k8sPatch sends one merge patch with the pod's service-account token.
func k8sPatch(path string, patch any) (int, []byte, error) {
	token, err := os.ReadFile(k8sSA + "/token")
	if err != nil {
		return 0, nil, err
	}
	pool := x509.NewCertPool()
	if ca, cerr := os.ReadFile(k8sSA + "/ca.crt"); cerr == nil {
		pool.AppendCertsFromPEM(ca)
	}
	c := &http.Client{
		Timeout:   20 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}},
	}
	b, err := json.Marshal(patch)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequest("PATCH", "https://kubernetes.default.svc"+path, bytes.NewReader(b))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+string(token))
	req.Header.Set("Content-Type", "application/merge-patch+json")
	resp, err := c.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, out, nil
}

// k8sNamespace is the namespace this pod runs in.
func k8sNamespace() string {
	ns, err := os.ReadFile(k8sSA + "/namespace")
	if err != nil {
		return "default"
	}
	return strings.TrimSpace(string(ns))
}

// agentNamespace says WHERE to look for the agent named svc.
//
// chaos answers in `default`, because that is where a session reaches it by
// name - but the per-leg crash-test agents live one namespace each, so that
// three OS legs crashing agents concurrently cannot tear down each other's
// sessions. They keep the label `app: plug` (their own self-update looks for
// it, and the update cells drive them), so they cannot be told apart by label:
// the fixture naming is the mapping, and it is a fixture, so that is fair -
// res-agent-<leg> is deployed in plug-res-<leg>, adm-agent-<leg> in
// plug-adm-<leg>. Anything else is looked for here, which is what the main
// agent needs.
func agentNamespace(svc string) string {
	if leg, ok := strings.CutPrefix(svc, "res-agent-"); ok {
		return "plug-res-" + leg
	}
	if leg, ok := strings.CutPrefix(svc, "adm-agent-"); ok {
		return "plug-adm-" + leg
	}
	return k8sNamespace()
}

// k8sRestartAgent deletes the agent's pod. The Deployment recreates it, which
// is what "the agent died mid-session" looks like on Kubernetes, and unlike a
// container restart it also exercises a genuinely new pod, so the boot-gc runs
// exactly as it would after a node event.
//
// The pod is found by NAMESPACE, not by label: every plug agent is labelled
// `app: plug` (the published manifest, and the per-leg fixtures copied from
// it), so the label says nothing about WHICH agent. This used to ask for
// `app=<svc>`, which no pod carries: the list came back empty, the handler
// answered 500 "no pod labelled", and the resilience cell, which discarded
// the reply, went on to assert a recovery from a restart that never happened.
// Three k8s legs were green on it from the day the cell was written.
// k8sAgentState is /agent-state on Kubernetes: the agent pod's phase and
// restarts, then its own last lines, which is where an agent says why a
// handshake failed. Reading the log needs `get` on pods/log in the agent's
// namespace, granted beside the delete in the chaos-crash Roles.
func k8sAgentState(w http.ResponseWriter, svc string) {
	ns := agentNamespace(svc)
	code, body, err := k8sDo("GET", "/api/v1/namespaces/"+ns+"/pods?labelSelector="+url.QueryEscape("app=plug"))
	if err != nil || code != 200 {
		http.Error(w, fmt.Sprintf("listing pods app=plug in %s: HTTP %d %v", ns, code, err), 500)
		return
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Status struct {
				Phase             string `json:"phase"`
				ContainerStatuses []struct {
					RestartCount int `json:"restartCount"`
					LastState    struct {
						Terminated *struct {
							ExitCode   int    `json:"exitCode"`
							Signal     int    `json:"signal"`
							Reason     string `json:"reason"`
							FinishedAt string `json:"finishedAt"`
						} `json:"terminated"`
					} `json:"lastState"`
				} `json:"containerStatuses"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	for _, p := range list.Items {
		restarts := 0
		died := ""
		for _, c := range p.Status.ContainerStatuses {
			restarts += c.RestartCount
			// How the previous run of the container ended, which the restart
			// count alone does not say: a crash (2), a kill (137, OOMKilled),
			// or a process that left by itself.
			if t := c.LastState.Terminated; t != nil {
				died += fmt.Sprintf(" last-exit=%d signal=%d reason=%s at=%s", t.ExitCode, t.Signal, t.Reason, t.FinishedAt)
			}
		}
		fmt.Fprintf(w, "pod=%s/%s phase=%s restarts=%d%s\n", ns, p.Metadata.Name, p.Status.Phase, restarts, died)
		code, logs, err := k8sDo("GET", "/api/v1/namespaces/"+ns+"/pods/"+p.Metadata.Name+"/log?tailLines=30")
		if err != nil || code != 200 {
			fmt.Fprintf(w, "(no log: HTTP %d %v)\n", code, err)
			continue
		}
		fmt.Fprintf(w, "--- last lines ---\n%s", logs)
	}
}

func k8sRestartAgent(svc string) error {
	ns := agentNamespace(svc)
	code, body, err := k8sDo("GET", "/api/v1/namespaces/"+ns+"/pods?labelSelector="+url.QueryEscape("app=plug"))
	if err != nil {
		return err
	}
	if code != 200 {
		return fmt.Errorf("listing pods app=plug in %s (for %s): HTTP %d", ns, svc, code)
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return err
	}
	if len(list.Items) == 0 {
		return fmt.Errorf("no pod labelled app=plug in namespace %s (agent %s)", ns, svc)
	}
	go func(name string) {
		time.Sleep(500 * time.Millisecond) // let the reply drain through the tunnel
		// Said out loud, as the docker path does: the caller was answered
		// before this fired, so a refused delete here would otherwise be a
		// cell failing minutes later with nothing naming the restart that
		// never happened.
		code, body, err := k8sDo("DELETE", "/api/v1/namespaces/"+ns+"/pods/"+name)
		if err != nil {
			log.Printf("restart-agent %s: deleting pod %s/%s: %v", svc, ns, name, err)
			return
		}
		if code >= 300 {
			log.Printf("restart-agent %s: deleting pod %s/%s: HTTP %d: %s", svc, ns, name, code, bytes.TrimSpace(body))
		}
	}(list.Items[0].Metadata.Name)
	return nil
}

// docker performs one Docker Engine API call over the unix socket.
func docker(method, path string) (*http.Response, error) {
	c := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sock)
			},
		},
		Timeout: 20 * time.Second,
	}
	req, err := http.NewRequest(method, "http://docker"+path, nil)
	if err != nil {
		return nil, err
	}
	return c.Do(req)
}

// agentID finds a running agent container by the labels its orchestrator gave
// it. Both schemes are scoped to the e2e stack, so a same-named service from
// anything else on the host can never be the target. svc selects WHICH agent
// (the per-leg crash-test ones, or the main one by default).
//
// Two schemes because the same chaos image serves both families: Compose labels
// a container with its service and project, Swarm labels a task with the
// stack-qualified service name. Trying Compose first and Swarm second means a
// cluster only ever matches its own.
func agentID(svc string) (string, error) {
	for _, label := range []string{
		`"com.docker.compose.service=` + svc + `","com.docker.compose.project=plug-e2e"`,
		`"com.docker.swarm.service.name=plug-e2e_` + svc + `"`,
	} {
		resp, err := docker("GET", "/containers/json?filters="+url.QueryEscape(`{"label":[`+label+`]}`))
		if err != nil {
			return "", err
		}
		var out []struct {
			ID string `json:"Id"`
		}
		derr := json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		if derr != nil {
			return "", derr
		}
		if len(out) > 0 {
			return out[0].ID, nil
		}
	}
	return "", fmt.Errorf("no running container for agent %q under compose or swarm labels", svc)
}

func main() {
	mux := http.NewServeMux()
	// /resolve?name=X - what a WORKLOAD in this cluster gets when it looks the
	// name up. Asked from in here rather than from the harness because that is
	// the only place the answer means anything: the address callers cache and
	// keep using is the cluster's, not the runner's.
	//
	// Go's resolver holds no cache of its own, so each call is a fresh question
	// to the cluster's DNS - which is what makes "same address before and after"
	// a statement about the cluster rather than about this process.
	mux.HandleFunc("/resolve", func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("name")
		if name == "" {
			http.Error(w, "name= required", http.StatusBadRequest)
			return
		}
		addrs, err := net.DefaultResolver.LookupHost(r.Context(), name)
		if err != nil {
			fmt.Fprintf(w, "unresolved: %v\n", err)
			return
		}
		fmt.Fprintln(w, strings.Join(addrs, ","))
	})
	// /rotate-secret?name=<secret>&key=<key>&value=<value>, Kubernetes only:
	// changes one key of a Secret in this namespace, as an operator rotating a
	// certificate would, while a session runs. The workload env cell then
	// reads the new value through the workload's share, which serves what the
	// kubelet keeps current. The Role grants patch on the cell's one Secret.
	mux.HandleFunc("/rotate-secret", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		name, key, value := q.Get("name"), q.Get("key"), q.Get("value")
		if !onK8s() {
			http.Error(w, "rotate-secret is for Kubernetes", http.StatusNotImplemented)
			return
		}
		if name == "" || key == "" || value == "" {
			http.Error(w, "name=, key= and value= required", http.StatusBadRequest)
			return
		}
		code, body, err := k8sPatch("/api/v1/namespaces/"+k8sNamespace()+"/secrets/"+url.PathEscape(name),
			map[string]any{"stringData": map[string]string{key: value}})
		if err != nil || code >= 300 {
			http.Error(w, fmt.Sprintf("patching secret %s: HTTP %d %v %s", name, code, err, bytes.TrimSpace(body)), 500)
			return
		}
		fmt.Fprintf(w, "rotated %s/%s\n", name, key)
	})
	mux.HandleFunc("/restart-agent", func(w http.ResponseWriter, r *http.Request) {
		svc := r.URL.Query().Get("svc")
		if svc == "" {
			svc = "agent"
		}
		if onK8s() {
			// The delete is scheduled inside, after the reply - same reason as below.
			if err := k8sRestartAgent(svc); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			fmt.Fprint(w, "restarting")
			return
		}
		id, err := agentID(svc)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		fmt.Fprint(w, "restarting") // answer FIRST - the path back dies with the agent
		go func() {
			time.Sleep(500 * time.Millisecond) // let the reply drain through the tunnel
			resp, err := docker("POST", "/containers/"+id+"/restart?t=0")
			if err != nil {
				// Said out loud, in the only place that can still speak: the
				// caller was answered before the restart fired, so a dropped
				// error here is a cell that fails three minutes later
				// complaining about a parked workload, with nothing anywhere
				// naming the restart that never happened.
				log.Printf("restart-agent %s: %v", svc, err)
				return
			}
			if resp.StatusCode >= 300 {
				body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
				log.Printf("restart-agent %s: docker answered %d: %s", svc, resp.StatusCode, bytes.TrimSpace(body))
			}
			resp.Body.Close()
		}()
	})
	// /kill-sessions?svc=<agent> drops every SSH SESSION on an agent while
	// leaving the agent itself running - the transport dies under live clients,
	// their keepalive notices, they reconnect and re-provision their names.
	//
	// That is the reconnect nobody could produce until now, and the one that
	// matters most: a laptop waking, a VPN switching, a Docker Desktop hiccup.
	// /restart-agent cannot stand in for it - a restarted agent runs its boot gc,
	// which sweeps its own signposts, so the address is legitimately lost and
	// the signpost REUSE (which keeps a Swarm VIP) never gets a chance to fire.
	//
	// HOW: the agent's container is FROZEN for half a minute (docker pause),
	// then let go. Frozen, it answers nothing: the clients' keepalive misses
	// twice, they drop the connection and dial again, and the moment the agent
	// runs again they are back on a new connection, forwards re-armed on new
	// ports, names to re-provision. The agent never restarted, which is the
	// whole point: no boot sweep, so its signposts are still there to reuse.
	//
	// It used to be a pkill of sshd's per-session processes, run inside the
	// agent. The agent has been its own SSH server for a long time, in an image
	// with neither sshd nor pkill: the exec failed, detached, and said nothing,
	// this handler went on answering "killing", and the cell that asked awarded
	// its tick for an address that stayed the same across a blip that never
	// happened. The cell now also wants the session's own word that it
	// reconnected (resilience.sh), so a blip that does not cut can no longer
	// pass for one that does.
	// /agent-state?svc=<agent> - WHY an agent is not answering, instead of the
	// cell reporting that it is not.
	//
	// The resilience cell restarts an agent by design and then waits for it. When
	// it never came back the cell said exactly that and nothing else, so three
	// red cells (the restore, then both update cells, which use that same agent)
	// pointed at one invisible cause. Twice we guessed at timeouts; the honest
	// first move is to look. Container state plus its last lines say whether it
	// crashed, is restarting, or simply took longer than we waited.
	mux.HandleFunc("/agent-state", func(w http.ResponseWriter, r *http.Request) {
		svc := r.URL.Query().Get("svc")
		if svc == "" {
			svc = "agent"
		}
		if onK8s() {
			k8sAgentState(w, svc)
			return
		}
		id, err := agentID(svc)
		if err != nil {
			http.Error(w, "no container for "+svc+": "+err.Error(), 500)
			return
		}
		resp, err := docker("GET", "/containers/"+id+"/json")
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		var insp struct {
			State struct {
				Status     string `json:"Status"`
				Running    bool   `json:"Running"`
				Restarting bool   `json:"Restarting"`
				ExitCode   int    `json:"ExitCode"`
				Error      string `json:"Error"`
				StartedAt  string `json:"StartedAt"`
				FinishedAt string `json:"FinishedAt"`
			} `json:"State"`
			RestartCount int `json:"RestartCount"`
		}
		derr := json.NewDecoder(resp.Body).Decode(&insp)
		resp.Body.Close()
		if derr != nil {
			http.Error(w, derr.Error(), 500)
			return
		}
		fmt.Fprintf(w, "status=%s running=%v restarting=%v exit=%d restarts=%d started=%s finished=%s\n",
			insp.State.Status, insp.State.Running, insp.State.Restarting,
			insp.State.ExitCode, insp.RestartCount, insp.State.StartedAt, insp.State.FinishedAt)
		if insp.State.Error != "" {
			fmt.Fprintf(w, "error=%s\n", insp.State.Error)
		}
		// Of THIS container, and of what the daemon still remembers: a task
		// Swarm replaced is another container, whose death is not here, and
		// the daemon keeps its last 256 events, of every container together.
		fmt.Fprint(w, "--- what Docker saw of this container, last 15 minutes (the daemon keeps 256 events in all; a replaced task is another container) ---\n"+agentEvents(id))
		// Its own last words. Docker multiplexes stdout/stderr with an 8-byte
		// header per frame when there is no TTY; strip it rather than print the
		// control bytes into a CI log.
		lg, err := docker("GET", "/containers/"+id+"/logs?stdout=1&stderr=1&tail=25")
		if err != nil {
			return
		}
		defer lg.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(lg.Body, 64<<10))
		fmt.Fprint(w, "--- last lines ---\n"+stripDockerFrames(raw))
	})

	mux.HandleFunc("/kill-sessions", func(w http.ResponseWriter, r *http.Request) {
		svc := r.URL.Query().Get("svc")
		if svc == "" {
			// Never a default: the agent this would fall back on is the one
			// every leg shares, and freezing it is freezing them all.
			http.Error(w, "kill-sessions needs svc=<the agent to freeze>: it has no default, the shared agent is not a test subject", 400)
			return
		}
		if onK8s() {
			// A pod cannot be frozen through the API this service speaks. Say
			// so plainly - the cell reports "not exercised" rather than
			// silently proving nothing.
			http.Error(w, "kill-sessions is docker/swarm only (a pod cannot be frozen through the API)", 501)
			return
		}
		id, err := agentID(svc)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		// Long enough for a client to give up on the connection: at the 5s
		// keepalive the cell runs with, two missed checks of 8s each are 21s
		// at the worst.
		frozen := frozenFor(r.URL.Query().Get("for"))
		fmt.Fprint(w, "killing") // answer FIRST - this request rides a session too
		go func() {
			time.Sleep(500 * time.Millisecond) // let the reply drain through the tunnel
			// No early return below: whatever the pause answered, and even when
			// its answer never came back (the daemon may have applied it all
			// the same), the unpause is attempted. An agent left frozen is an
			// agent lost to every cell after this one.
			if resp, err := docker("POST", "/containers/"+id+"/pause"); err != nil {
				log.Printf("kill-sessions %s: pause: %v", svc, err)
			} else {
				if resp.StatusCode >= 300 {
					body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
					log.Printf("kill-sessions %s: docker answered %d to pause: %s", svc, resp.StatusCode, bytes.TrimSpace(body))
				}
				resp.Body.Close()
			}
			time.Sleep(frozen)
			thaw(svc, func() (int, error) {
				resp, err := docker("POST", "/containers/"+id+"/unpause")
				if err != nil {
					return 0, err
				}
				resp.Body.Close()
				return resp.StatusCode, nil
			}, 2*time.Second)
		}()
	})
	// /rm-signpost?name=<n> deletes the signpost a LIVE session created, without
	// touching the session itself. That is precisely the state a rebooted
	// agent's boot gc leaves behind - session alive, signpost gone - and the
	// only way to test that the name stays its owner's. Name ownership used to
	// be read off the signpost, so "no signpost" meant "free".
	mux.HandleFunc("/rm-signpost", func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("name")
		if name == "" {
			http.Error(w, "name required", 400)
			return
		}
		if onK8s() {
			// On Kubernetes the signpost is not a sidecar object: the agent
			// creates (or repoints) a Service CALLED the name itself, so that is
			// what has to go for the session to be left without one.
			code, _, err := k8sDo("DELETE", "/api/v1/namespaces/"+k8sNamespace()+"/services/"+name)
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			if code >= 300 {
				http.Error(w, fmt.Sprintf("deleting Service %s: HTTP %d", name, code), 404)
				return
			}
			fmt.Fprint(w, "removed")
			return
		}
		sp, gone := "plug-sp-"+name, false
		// Swarm shape first, then the standalone container one - a given cluster
		// has exactly one of them, and the other simply 404s.
		for _, path := range []string{"/services/" + sp, "/containers/" + sp + "?force=1"} {
			resp, err := docker("DELETE", path)
			if err != nil {
				continue
			}
			if resp.StatusCode < 300 {
				gone = true
			}
			resp.Body.Close()
		}
		if !gone {
			http.Error(w, "no signpost for "+name, 404)
			return
		}
		fmt.Fprint(w, "removed")
	})
	panic(http.ListenAndServe(":8095", mux))
}

// agentEvents is what Docker recorded about a container over the last quarter
// of an hour: each death with its exit code, each signal sent through the API,
// each start, an out-of-memory kill.
//
// The state printed above forgets all of it at the next start: ExitCode is the
// running process's, zero, and the restart count goes back to zero at every
// restart asked through the API. Twice an agent died between two lines of the
// admission cell and came back within a tenth of a second, and all that was
// left was "restarts=1" and a log with nothing between two boots: nothing to
// say whether it crashed (2), was killed (137, with an oom line before it), or
// left by itself (0, 1). A death with no kill line before it is a process that
// ended without Docker asking.
func agentEvents(id string) string {
	now := time.Now()
	filters := url.QueryEscape(`{"container":["` + id + `"],"event":["die","oom","kill","start","restart","pause","unpause"]}`)
	resp, err := docker("GET", fmt.Sprintf("/events?since=%d&until=%d&filters=%s", now.Add(-15*time.Minute).Unix(), now.Unix(), filters))
	if err != nil {
		return "(no events: " + err.Error() + ")\n"
	}
	defer resp.Body.Close()
	return formatEvents(resp.Body)
}

// formatEvents turns Docker's event stream into one line per event: when,
// what, and the two attributes that say how a container ended (the exit code
// of a die, the signal of a kill).
func formatEvents(r io.Reader) string {
	var b strings.Builder
	dec := json.NewDecoder(io.LimitReader(r, 256<<10))
	for {
		var ev struct {
			Action   string `json:"Action"`
			TimeNano int64  `json:"timeNano"`
			Actor    struct {
				Attributes map[string]string `json:"Attributes"`
			} `json:"Actor"`
		}
		if err := dec.Decode(&ev); err != nil {
			break
		}
		line := time.Unix(0, ev.TimeNano).UTC().Format("15:04:05.000") + " " + ev.Action
		for _, k := range []string{"exitCode", "signal"} {
			if v := ev.Actor.Attributes[k]; v != "" {
				line += " " + k + "=" + v
			}
		}
		b.WriteString(line + "\n")
	}
	if b.Len() == 0 {
		return "(nothing)\n"
	}
	return b.String()
}

// thaw unpauses until the daemon says the container runs: 204 for "unpaused",
// 409 for "it is not paused", which is the same state reached another way (a
// restart took it out of the pause). Anything else is asked again, a few
// times: the one unpause this used to send was also the only thing between a
// daemon's bad second and an agent frozen for the rest of the run.
func thaw(svc string, unpause func() (int, error), every time.Duration) bool {
	for attempt := 1; attempt <= 5; attempt++ {
		code, err := unpause()
		if err == nil && (code == 204 || code == 409) {
			return true
		}
		log.Printf("kill-sessions %s: unpause attempt %d: status %d, %v", svc, attempt, code, err)
		time.Sleep(every)
	}
	log.Printf("kill-sessions %s: the agent may still be FROZEN: five unpauses were not acknowledged", svc)
	return false
}

// frozenFor is how long /kill-sessions keeps the agent frozen: what the caller
// asked with for=, within two minutes, and 30s otherwise. An agent frozen for
// longer than a cell lasts would be lost to the cells after it.
func frozenFor(asked string) time.Duration {
	if d, err := time.ParseDuration(asked); err == nil && d > 0 && d <= 2*time.Minute {
		return d
	}
	return 30 * time.Second
}

// stripDockerFrames removes the 8-byte stream header Docker puts in front of
// every log frame when the container has no TTY. Without this the CI log gets
// control bytes where the agent's own words should be.
func stripDockerFrames(b []byte) string {
	var out []byte
	for len(b) >= 8 {
		n := int(b[4])<<24 | int(b[5])<<16 | int(b[6])<<8 | int(b[7])
		if n < 0 || n > len(b)-8 {
			out = append(out, b[8:]...)
			break
		}
		out = append(out, b[8:8+n]...)
		b = b[8+n:]
	}
	return string(out)
}
