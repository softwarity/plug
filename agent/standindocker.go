package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The stand-in (standin.go) on Docker.
//
// On Swarm the service itself runs it: same name, same VIP, same networks,
// published ports, labels, log driver and volumes, another image and command.
// What was replaced is in a label of the service, written by the same update,
// and goes back from there. Nothing is scaled and no second service exists,
// so a volume, a constraint or a published port has nobody else to follow.
//
// A container cannot be changed once it is created. On plain Docker and
// Compose the workload's is stopped, as it always was, and the signpost that
// carries its name is the stand-in: it is given its volumes, its log
// configuration and its labels, all but those Compose finds its own
// containers by.

const (
	standinSessionLabel = "plug.standin.session"
	composeLabels       = "com.docker.compose."
	composeServiceLabel = "com.docker.compose.service"
	agentBinaryPath     = "/usr/local/bin/plug-agent"
)

// dockerStandinSaved is what a Swarm service's stand-in replaced, as it was.
// Kept raw: it is put back, not read.
type dockerStandinSaved struct {
	Container     map[string]any `json:"container"`
	Networks      any            `json:"networks,omitempty"`
	RestartPolicy any            `json:"restart,omitempty"`
	Placement     any            `json:"placement,omitempty"`
	Update        any            `json:"update,omitempty"`
}

type swarmStandinReceipt struct {
	Owner   string             `json:"owner"`
	Agent   string             `json:"agent"` // the agent that wrote it (selfInfo.owner), whose session it is to judge
	Session string             `json:"session"`
	Names   []string           `json:"names"`
	Image   string             `json:"image"` // the stand-in's, to tell a release from it
	Saved   dockerStandinSaved `json:"saved"`
}

// swarmReceiptOf reads the receipt in a service's spec.
func swarmReceiptOf(spec map[string]any) (r swarmStandinReceipt, held bool, err error) {
	raw := asString(asMap(spec["Labels"])[standinAnn])
	if raw == "" {
		return r, false, nil
	}
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		return r, true, fmt.Errorf("its receipt cannot be read: %v", err)
	}
	return r, true, nil
}

func setSwarmReceipt(spec map[string]any, r swarmStandinReceipt) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	labels := asMap(spec["Labels"])
	if labels == nil {
		labels = map[string]any{}
		spec["Labels"] = labels
	}
	labels[standinAnn] = string(b)
	return nil
}

func putBack(m map[string]any, key string, v any) {
	if v == nil {
		delete(m, key)
		return
	}
	m[key] = v
}

// withoutSwarmStandin is the spec with the workload back. An image released
// in the middle of the session stays.
func withoutSwarmStandin(spec map[string]any) (map[string]any, error) {
	r, held, err := swarmReceiptOf(spec)
	if !held || err != nil {
		return spec, err
	}
	out := deepCopyJSON(spec).(map[string]any)
	task := asMap(out["TaskTemplate"])
	if task == nil || r.Saved.Container == nil {
		return nil, errors.New("its receipt names no container")
	}
	container := deepCopyJSON(r.Saved.Container).(map[string]any)
	if now := asString(asMap(task["ContainerSpec"])["Image"]); now != "" && now != r.Image {
		container["Image"] = now
	}
	task["ContainerSpec"] = container
	putBack(task, "Networks", r.Saved.Networks)
	putBack(task, "RestartPolicy", r.Saved.RestartPolicy)
	putBack(task, "Placement", r.Saved.Placement)
	putBack(out, "UpdateConfig", r.Saved.Update)
	labels := asMap(out["Labels"])
	delete(labels, standinAnn)
	delete(labels, standinSilentAnn)
	return out, nil
}

// swarmService reads a service into out as its workload has it: one a
// stand-in runs in is read from what it replaced.
func swarmService(id string, out any) (int, error) {
	var raw map[string]any
	code, err := dockerAPI("GET", "/services/"+id, nil, &raw)
	if err != nil || code != 200 {
		return code, err
	}
	if spec := asMap(raw["Spec"]); spec != nil {
		if back, err := withoutSwarmStandin(spec); err == nil {
			raw["Spec"] = back
		}
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return code, err
	}
	return code, json.Unmarshal(b, out)
}

// editService applies f to a service's spec, again when somebody else changed
// it in between. f returning nil leaves it.
func editService(id string, f func(spec map[string]any) (map[string]any, error)) error {
	for i := 0; ; i++ {
		var s struct {
			ID      string         `json:"ID"`
			Version swarmVersion   `json:"Version"`
			Spec    map[string]any `json:"Spec"`
		}
		if _, err := dockerAPI("GET", "/services/"+id, nil, &s); err != nil {
			return err
		}
		after, err := f(s.Spec)
		if err != nil || after == nil {
			return err
		}
		_, err = dockerAPI("POST", serviceUpdatePath(s.ID, s.Version), after, nil)
		if err == nil || !strings.Contains(err.Error(), "out of sequence") || i == standinEditTries {
			return err
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// withSwarmStandin is base with the stand-in in the workload's task. node is
// where the workload's last task ran, for a volume that exists nowhere else.
func withSwarmStandin(base map[string]any, r swarmStandinReceipt, container map[string]any, nets []string, alias, node string) (map[string]any, error) {
	out := deepCopyJSON(base).(map[string]any)
	task := asMap(out["TaskTemplate"])
	if task == nil || asMap(task["ContainerSpec"]) == nil {
		return nil, errors.New("it runs no container")
	}
	r.Saved = dockerStandinSaved{Container: asMap(task["ContainerSpec"]), Networks: task["Networks"], RestartPolicy: task["RestartPolicy"],
		Placement: task["Placement"], Update: out["UpdateConfig"]}
	r.Image = asString(container["Image"])
	task["ContainerSpec"] = container
	var attached []any
	for _, n := range asSlice(deepCopyJSON(task["Networks"])) {
		m := asMap(n)
		if slices.Contains(nets, asString(m["Target"])) {
			m["Aliases"] = append(asSlice(m["Aliases"]), alias)
		}
		attached = append(attached, m)
	}
	putBack(task, "Networks", nilIfEmpty(attached))
	task["RestartPolicy"] = map[string]any{"Condition": "any"}
	if node != "" {
		place, _ := deepCopyJSON(task["Placement"]).(map[string]any)
		if place == nil {
			place = map[string]any{}
		}
		place["Constraints"] = append(asSlice(place["Constraints"]), "node.id=="+node)
		task["Placement"] = place
	}
	// The workload goes first: two of them on one name would share its
	// requests, and one volume is not for two.
	out["UpdateConfig"] = map[string]any{"Parallelism": 0, "Order": "stop-first", "FailureAction": "continue"}
	labels := asMap(out["Labels"])
	if labels != nil {
		delete(labels, standinSilentAnn)
	}
	return out, setSwarmReceipt(out, r)
}

func nilIfEmpty(l []any) any {
	if len(l) == 0 {
		return nil
	}
	return l
}

// standinEnviron is the stand-in's own environment on Docker.
func standinEnviron(token string, ports []string, plan sharePlan, ownerOf string, ids helperIDs) []string {
	ports = append([]string(nil), ports...)
	sort.Strings(ports)
	env := []string{standinKeyEnv + "=" + standinKey(token), standinPortsEnv + "=" + strings.Join(slices.Compact(ports), " ")}
	if !plan.empty() {
		env = append(env, standinShareEnv+"=1")
	}
	if ownerOf != "" {
		env = append(env, standinOwnerEnv+"="+ownerOf)
	}
	if u := ids.user(); u != "" {
		env = append(env, standinUserEnv+"="+u)
	}
	return env
}

func askedPorts(pairs []portPair) []string {
	out := make([]string, len(pairs))
	for i, p := range pairs {
		out[i] = p.cluster
	}
	return out
}

// swarmSharePlan is what a service's stand-in serves: its secrets and configs,
// and its data volumes, each mounted a second time under liveRoot.
func swarmSharePlan(spec map[string]any, mounts []dockerMount, leaveOut map[string]bool) (plan sharePlan, specs []map[string]any, secrets, configs []any, ownerOf string) {
	container := asMap(asMap(spec["TaskTemplate"])["ContainerSpec"])
	raws := func(key string) (out []json.RawMessage) {
		for _, v := range asSlice(container[key]) {
			if b, err := json.Marshal(v); err == nil {
				out = append(out, b)
			}
		}
		return out
	}
	secrets, spaths, snotes := swarmShareFiles(raws("Secrets"), "SecretName", secretsMount, leaveOut)
	configs, cpaths, cnotes := swarmShareFiles(raws("Configs"), "ConfigName", "", leaveOut)
	plan = sharePlan{files: append(spaths, cpaths...), notes: append(snotes, cnotes...)}
	sort.Strings(plan.files)
	for _, dest := range dataVolumePaths(mounts) {
		if leftOut(path.Clean(dest), leaveOut) {
			continue
		}
		m, _ := pickDockerMount(dest, mounts)
		if m == nil {
			continue
		}
		s := mountSpec(m)
		s["Target"] = liveRoot + path.Clean(dest)
		specs = append(specs, s)
		plan.paths = append(plan.paths, path.Clean(dest))
		if ownerOf == "" {
			ownerOf = liveRoot + path.Clean(dest)
		}
	}
	return plan, specs, secrets, configs, ownerOf
}

// dockerStandin answers the stand-in verb on Docker; with no pairs, where the
// session's stand-in is.
func dockerStandin(name string, pairs []portPair, session, token string, leaveOut map[string]bool) {
	self, err := dockerSelf()
	if err != nil {
		answer("error: %v", err)
	}
	if self.service != "" && swarmManager() {
		swarmStandin(name, pairs, session, token, leaveOut, self)
	}
	containerStandin(name, pairs, session, token, leaveOut, self)
}

func swarmStandin(name string, pairs []portPair, session, token string, leaveOut map[string]bool, self selfInfo) {
	nets := self.overlayNets()
	if len(nets) == 0 {
		answer("error: none: this agent is on no overlay network")
	}
	own, err := swarmNameOwner(name, self)
	if err != nil {
		answer(ownersUnknownRefusal, name, err)
	}
	switch {
	case own == nil || own.isAgent:
		// The agent's own service: serve-name says why it cannot be taken.
		answer("error: none: no service answers to %q", name)
	case own.viaAlias && !strings.HasSuffix(own.name, "_"+name):
		standinUnsupported("%q is an alias of the service %s, which has a name of its own", name, own.name)
	}
	w, _ := swarmWorkloadMounts(name, self)
	status := dockerProcStatus(w.containers...)
	ids, _ := workloadIDs(status, swarmDeclaredIDs(w, status))
	owner := sessionOwner(self.relayTarget(), pairs)
	alias := standinShareName(name, session)
	var plan sharePlan
	var refused error
	err = editService(own.id, func(spec map[string]any) (map[string]any, error) {
		r, held, rerr := swarmReceiptOf(spec)
		if rerr != nil {
			refused = fmt.Errorf("the service %s: %v (label %s)", own.name, rerr, standinAnn)
			return nil, nil
		}
		mine := held && r.Session == session
		if len(pairs) == 0 && !mine {
			answer("error: none: this session holds no stand-in for %q", name)
		}
		if held && !mine && sessionLive(r.Owner) {
			refused = fmt.Errorf(nameHeldRefusal, name, heldBy(name, ownerPort(r.Owner)))
			return nil, nil
		}
		base, err := withoutSwarmStandin(spec)
		if err != nil {
			return nil, err
		}
		var specs []map[string]any
		var secrets, configs []any
		var ownerOf string
		plan, specs, secrets, configs, ownerOf = swarmSharePlan(base, w.mounts, leaveOut)
		current := asMap(asMap(spec["TaskTemplate"])["ContainerSpec"])
		listening := strings.Fields(envMapOf(anyStringsOf(current["Env"]))[standinPortsEnv])
		if mine && len(pairs) == 0 {
			return nil, nil
		}
		names := []string{name}
		if mine {
			for _, n := range r.Names {
				if n != name {
					names = append(names, n)
				}
			}
		}
		if mine && asString(current["Image"]) == r.Image && slices.Contains(r.Names, name) && containsAll(listening, askedPorts(pairs)) {
			// Still there: only who answers for it changes, which restarts nothing.
			out := deepCopyJSON(spec).(map[string]any)
			r.Owner, r.Agent = owner, self.owner()
			delete(asMap(out["Labels"]), standinSilentAnn)
			return out, setSwarmReceipt(out, r)
		}
		if mine {
			listening = append(listening, askedPorts(pairs)...)
		} else {
			listening = askedPorts(pairs)
		}
		for _, p := range asSlice(asMap(base["EndpointSpec"])["Ports"]) {
			if n, ok := asInt64(asMap(p)["TargetPort"]); ok && asString(asMap(p)["Protocol"]) != "udp" {
				listening = append(listening, strconv.FormatInt(n, 10))
			}
		}
		container := map[string]any{
			"Image":           pinnedImage(signpostImage(self.image)),
			"Command":         []any{agentBinaryPath, standinVerb},
			"Env":             standinEnviron(token, listening, plan, ownerOf, ids),
			"StopGracePeriod": int64(2 * standinLastLines),
		}
		if l := asMap(asMap(base["TaskTemplate"])["ContainerSpec"])["Labels"]; l != nil {
			container["Labels"] = l
		}
		if len(specs) > 0 {
			container["Mounts"] = specs
		}
		if len(secrets) > 0 {
			container["Secrets"] = secrets
		}
		if len(configs) > 0 {
			container["Configs"] = configs
		}
		node := ""
		if len(specs) > 0 && !own.global && own.replicas < 2 {
			node = w.node
		}
		return withSwarmStandin(base, swarmStandinReceipt{Owner: owner, Agent: self.owner(), Session: session, Names: names}, container, swarmNetTargets(nets), alias, node)
	})
	if refused != nil {
		answer("%s", withErrorPrefix(refused.Error()))
	}
	if err != nil {
		answer("error: taking the place of the service %s: %v", own.name, err)
	}
	ips, note, err := swarmAwaitStandin(own.id, nets, standinStartWait)
	if err != nil {
		if len(pairs) == 0 {
			answer("error: the service %s: %v", own.name, err)
		}
		if _, rerr := swarmRestoreStandin(own.id); rerr != nil {
			answer("error: the stand-in for the service %s did not start (%v), and putting the workload back failed: %v - the sweep retries every minute", own.name, err, rerr)
		}
		answer("error: the stand-in for the service %s did not start, and the workload is being put back: %v", own.name, err)
	}
	if note != "" {
		plan.notes = append(plan.notes, note)
	}
	answer("%s", standinReply("service/"+own.name, alias, ips, mountAllow(self.addrs()...), askedPorts(pairs), self.relayTarget(), pairs, plan))
}

func anyStringsOf(v any) []string {
	var out []string
	for _, x := range asSlice(v) {
		out = append(out, asString(x))
	}
	return out
}

func containsAll(have, want []string) bool {
	for _, w := range want {
		if !slices.Contains(have, w) {
			return false
		}
	}
	return true
}

// swarmNetTargets are the networks as a service's spec may name them: by name
// and by id.
func swarmNetTargets(nets []string) []string {
	out := append([]string(nil), nets...)
	for _, n := range nets {
		var ni struct {
			Id string `json:"Id"`
		}
		if _, err := dockerAPI("GET", "/networks/"+n, nil, &ni); err == nil && ni.Id != "" {
			out = append(out, ni.Id)
		}
	}
	return out
}

// swarmAwaitStandin waits until the service's tasks are stand-ins that run and
// none of the workload's is left.
func swarmAwaitStandin(id string, nets []string, budget time.Duration) (ips []string, note string, err error) {
	type task struct {
		DesiredState string `json:"DesiredState"`
		Spec         struct {
			ContainerSpec struct {
				Command []string `json:"Command"`
			} `json:"ContainerSpec"`
		} `json:"Spec"`
		Status struct {
			State string `json:"State"`
			Err   string `json:"Err"`
		} `json:"Status"`
		NetworksAttachments []struct {
			Network struct {
				Spec struct {
					Name string `json:"Name"`
				} `json:"Spec"`
			} `json:"Network"`
			Addresses []string `json:"Addresses"`
		} `json:"NetworksAttachments"`
	}
	deadline := time.Now().Add(budget)
	for {
		var tasks []task
		_, lerr := dockerAPI("GET", "/tasks?filters="+dockerFilters(map[string][]string{"service": {id}}), nil, &tasks)
		ips = nil
		starting, stopping, failed, why := 0, 0, 0, ""
		for _, t := range tasks {
			over := false
			switch t.Status.State {
			case "complete", "shutdown", "failed", "rejected", "remove", "orphaned":
				over = true
			}
			cmd := t.Spec.ContainerSpec.Command
			mine := len(cmd) > 1 && cmd[0] == agentBinaryPath && cmd[1] == standinVerb
			switch {
			case !mine && over:
			case !mine:
				stopping++
			case over:
				if t.Status.State == "failed" || t.Status.State == "rejected" {
					failed++
					why = t.Status.Err
				}
			case t.DesiredState != "running" && t.DesiredState != "ready":
			case t.Status.State == "running":
				for _, a := range t.NetworksAttachments {
					if !slices.Contains(nets, a.Network.Spec.Name) || len(a.Addresses) == 0 {
						continue
					}
					if ip, _, err := net.ParseCIDR(a.Addresses[0]); err == nil {
						ips = append(ips, ip.String())
						break
					}
				}
			default:
				starting++
				if t.Status.Err != "" {
					why = t.Status.Err
				}
			}
		}
		if lerr == nil && len(ips) > 0 && starting == 0 && stopping == 0 {
			return ips, "", nil
		}
		if failed >= 3 && len(ips) == 0 {
			return nil, "", errors.New(why)
		}
		if time.Now().After(deadline) {
			if len(ips) > 0 {
				return ips, fmt.Sprintf("%d task(s) of the workload are still stopping, and may take work until they have", stopping), nil
			}
			if lerr != nil {
				return nil, "", lerr
			}
			if why != "" {
				why = ": " + why
			}
			return nil, "", fmt.Errorf("no task of it ran within %s%s", budget, why)
		}
		time.Sleep(standinPoll)
	}
}

// swarmRestoreStandin puts a service's workload back. False when it had no
// stand-in.
func swarmRestoreStandin(id string) (bool, error) {
	was := false
	err := editService(id, func(spec map[string]any) (map[string]any, error) {
		_, held, err := swarmReceiptOf(spec)
		if was = held; !held || err != nil {
			return nil, err
		}
		return withoutSwarmStandin(spec)
	})
	return was, err
}

type swarmStandinHeld struct {
	id, name, silent string
	receipt          swarmStandinReceipt
	err              error
}

func swarmStandins() ([]swarmStandinHeld, error) {
	var list []struct {
		ID   string         `json:"ID"`
		Spec map[string]any `json:"Spec"`
	}
	// A stand-in's receipt is a label of its service, so the manager is asked
	// for the services that carry it: the whole spec of each is decoded here,
	// and a Swarm's every service was a lot to read for the few a session holds.
	if _, err := dockerAPI("GET", "/services?filters="+dockerFilters(map[string][]string{"label": {standinAnn}}), nil, &list); err != nil {
		return nil, err
	}
	var out []swarmStandinHeld
	for _, s := range list {
		if r, held, err := swarmReceiptOf(s.Spec); held {
			out = append(out, swarmStandinHeld{s.ID, asString(s.Spec["Name"]), asString(asMap(s.Spec["Labels"])[standinSilentAnn]), r, err})
		}
	}
	return out, nil
}

// swarmUnserveStandin releases a name a service's stand-in serves.
func swarmUnserveStandin(name string) (bool, error) {
	list, err := swarmStandins()
	if err != nil {
		return false, err
	}
	for _, h := range list {
		if !slices.Contains(h.receipt.Names, name) {
			continue
		}
		if len(h.receipt.Names) == 1 {
			_, err := swarmRestoreStandin(h.id)
			return true, err
		}
		return true, editService(h.id, func(spec map[string]any) (map[string]any, error) {
			r, held, err := swarmReceiptOf(spec)
			if !held || err != nil {
				return nil, err
			}
			r.Names = slices.DeleteFunc(r.Names, func(n string) bool { return n == name })
			out := deepCopyJSON(spec).(map[string]any)
			return out, setSwarmReceipt(out, r)
		})
	}
	return false, nil
}

// swarmSweepStandins puts back the services whose session is gone for good.
// One another live agent replaced is that agent's to judge (the sweep's rule
// 3): every agent of a Swarm sees every service, and one on another network
// reaches no session but its own. It took each for dead, and put the workload
// back in the middle of it.
func swarmSweepStandins(mine string, now time.Time) {
	sweep(func() []sweepItem {
		list, err := swarmStandins()
		if err != nil {
			gcNote("cannot list the services (%v): those a dead session replaced were NOT put back", err)
		}
		items := make([]sweepItem, 0, len(list))
		for _, h := range list {
			it := standinSweepItem("service "+h.name, h.receipt.Owner, h.silent, h.err, now,
				func(v string) {
					_ = editService(h.id, func(spec map[string]any) (map[string]any, error) {
						out := deepCopyJSON(spec).(map[string]any)
						labels := asMap(out["Labels"])
						if labels == nil {
							return nil, nil
						}
						if v == "" {
							delete(labels, standinSilentAnn)
						} else {
							labels[standinSilentAnn] = v
						}
						return out, nil
					})
				},
				func() error { _, err := swarmRestoreStandin(h.id); return err },
				func() { swarmSweepStandins(mine, time.Now()) },
				"its receipt is the "+standinAnn+" label, and `docker service rollback` puts it back by hand")
			it.held = func() bool { return h.receipt.Agent != mine && ownerAlive(h.receipt.Agent, true) }
			items = append(items, it)
		}
		return items
	})
}

// silences remembers since when a container's session has not answered. A
// container's labels cannot be written after the fact, and one agent holds the
// daemon's socket, so memory is enough: an agent that restarts, which is what
// the grace is for, starts the count again.
type silences struct {
	mu    sync.Mutex
	since map[string]time.Time
}

var standinSilence = &silences{since: map[string]time.Time{}}

// within: id has been silent for less than the grace. The first time counts
// from now, and has the sweep look again when it is over.
func (s *silences) within(id string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, known := s.since[id]
	if !known {
		s.since[id] = now
		standinLater(standinSilentGrace+time.Second, dockerGC)
		return true
	}
	if now.Sub(t) < standinSilentGrace {
		return true
	}
	delete(s.since, id)
	return false
}

func (s *silences) forget(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.since, id)
}

// standinLabels are the labels the stand-in's container takes from the
// workload's: what a collector or a proxy finds it by. Compose's own are left,
// all but the service's name: Compose finds its containers by the project's
// label, and would count this one as its own.
func standinLabels(workload map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range workload {
		if !strings.HasPrefix(k, composeLabels) || k == composeServiceLabel {
			out[k] = v
		}
	}
	return out
}

func containerStandin(name string, pairs []portPair, session, token string, leaveOut map[string]bool, self selfInfo) {
	nets := self.attachableNets()
	if len(nets) == 0 {
		answer("error: none: this agent is on no network a stand-in can join")
	}
	var held struct {
		Config struct {
			Entrypoint []string          `json:"Entrypoint"`
			Labels     map[string]string `json:"Labels"`
		} `json:"Config"`
	}
	code, err := dockerAPI("GET", "/containers/"+signpostName(name)+"/json", nil, &held)
	there := err == nil && code == 200
	mine := there && held.Config.Labels[standinSessionLabel] == session
	if len(pairs) == 0 && !mine {
		answer("error: none: this session holds no stand-in for %q", name)
	}
	if there && !mine {
		if o := held.Config.Labels[signpostOwnerLabel]; o != "" && o != self.owner() && ownerAlive(o, false) {
			answer("error: %q is served here by another plug agent (%s), which is still running: "+
				"two agents on one host cannot both own a name. Use a different name, or stop that agent.", name, o)
		}
		if own := signpostOwner(held.Config.Labels, held.Config.Entrypoint); sessionLive(own) {
			answer(nameHeldRefusal, name, heldBy(name, ownerPort(own)))
		}
		if err := restoreContainerParked(name); err != nil {
			answer("error: restoring what the previous %s session parked: %v", name, err)
		}
	}
	// What is parked already stays parked: the session asks again after a
	// reconnection, and the workload must not come back for the time of it.
	var parked []string
	if mine {
		for _, id := range strings.Split(held.Config.Labels[parkedContainersLabel], ",") {
			if id = strings.TrimSpace(id); id != "" {
				parked = append(parked, id)
			}
		}
	}
	var owners []owner
	if !mine {
		owners, err = nameOwners(name, nets)
		if err != nil {
			answer(ownersUnknownRefusal, name, err)
		}
		if len(owners) == 0 || agentAmongOwners(owners, self) != nil {
			answer("error: none: no container answers to %q", name)
		}
		for _, o := range owners {
			parked = append(parked, o.id)
		}
	}
	if len(parked) == 0 {
		answer("error: none: no container answers to %q", name)
	}
	var w struct {
		Config struct {
			User   string            `json:"User"`
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
		HostConfig struct {
			LogConfig map[string]any `json:"LogConfig"`
		} `json:"HostConfig"`
		Mounts []dockerMount `json:"Mounts"`
	}
	if _, err := dockerAPI("GET", "/containers/"+parked[0]+"/json", nil, &w); err != nil {
		answer("error: reading the container behind %q: %v", name, err)
	}
	plan, specs, ownerOf := dockerSharePlan(w.Mounts, leaveOut)
	alias := standinShareName(name, session)
	owner := sessionOwner(self.relayTarget(), pairs)
	reply := func() string {
		return standinReply("container/"+name, alias, []string{signpostName(name)}, mountAllow(self.addrs()...), askedPorts(pairs), self.relayTarget(), pairs, plan)
	}
	if mine {
		if len(pairs) == 0 || held.Config.Labels[sessionOwnerLabel] == owner {
			answer("%s", reply())
		}
		if err := dockerRemoveGone(signpostName(name)); err != nil {
			answer("error: replacing the stand-in of %q: %v", name, err)
		}
	}
	ids, _ := workloadIDs(dockerProcStatus(parked[0]), declaredIDs(w.Config.User))
	labels := standinLabels(w.Config.Labels)
	for k, v := range map[string]string{
		signpostLabel:         "1",
		signpostNameLabel:     name,
		signpostOwnerLabel:    self.owner(),
		sessionOwnerLabel:     owner,
		standinSessionLabel:   session,
		parkedContainersLabel: strings.Join(parked, ","),
	} {
		labels[k] = v
	}
	endpoints := map[string]any{}
	for _, n := range nets {
		endpoints[n] = map[string]any{"Aliases": []string{name, alias}}
	}
	host := map[string]any{"NetworkMode": nets[0], "RestartPolicy": map[string]any{"Name": "unless-stopped"}}
	if len(specs) > 0 {
		host["Mounts"] = specs
	}
	if asString(w.HostConfig.LogConfig["Type"]) != "" {
		host["LogConfig"] = w.HostConfig.LogConfig
	}
	body := map[string]any{
		"Image":            signpostImage(self.image),
		"Entrypoint":       []string{agentBinaryPath, standinVerb},
		"Env":              standinEnviron(token, askedPorts(pairs), plan, ownerOf, ids),
		"Labels":           labels,
		"HostConfig":       host,
		"NetworkingConfig": map[string]any{"EndpointsConfig": map[string]any{nets[0]: endpoints[nets[0]]}},
	}
	back := func() string {
		if failed := restartParkedContainers(strings.Join(parked, ",")); len(failed) > 0 {
			return " - and " + strings.Join(failed, ", ") + " could not be restarted: start it by hand"
		}
		return ""
	}
	id, step, network, err := createAttachedContainer(signpostName(name), body, nets[1:], endpoints)
	if err != nil {
		what := map[createStep]string{stepCreate: "creating", stepAttach: "attaching to " + network, stepStart: "starting"}[step]
		answer("error: %s the stand-in of %q: %v%s", what, name, err, back())
	}
	// Stopped once the stand-in is up: a name with no address at all would be
	// looked up outside. The daemon answers when the container has exited.
	for _, o := range owners {
		if _, err := dockerAPI("POST", "/containers/"+o.id+"/stop", nil, nil); err != nil {
			why := back()
			_, _ = dockerAPI("DELETE", "/containers/"+id+"?force=1", nil, nil)
			answer("error: stopping %s, which %q stands in for: %v%s", o.name, name, err, why)
		}
	}
	answer("%s", reply())
}
