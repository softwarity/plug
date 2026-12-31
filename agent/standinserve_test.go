package agent

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func listenLocal(t *testing.T, f func(net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() { _ = acceptAll(ln, f) }()
	return ln.Addr().String()
}

func hello(t *testing.T, addr, line string) (net.Conn, string) {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintln(c, line)
	reply, _ := bufio.NewReader(c).ReadString('\n')
	return c, strings.TrimSpace(reply)
}

func frame(stream byte, s string) []byte {
	b := append([]byte{stream}, binary.BigEndian.AppendUint32(nil, uint32(len(s)))...)
	return append(b, s...)
}

func TestStandinWritesTheSessionsOutput(t *testing.T) {
	out, errOut := &syncBuf{}, &syncBuf{}
	s := &standin{key: standinKey("tok"), out: [2]io.Writer{out, errOut}}
	addr := listenLocal(t, s.control)
	c, reply := hello(t, addr, `{"token":"tok","relays":{}}`)
	if reply != "ok" {
		t.Fatalf("reply %q", reply)
	}
	_, _ = c.Write(append(frame(1, "{\"audit\":1}\n"), frame(2, "oops\n")...))
	for i := 0; i < 100 && errOut.String() == ""; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if out.String() != "{\"audit\":1}\n" || errOut.String() != "oops\n" {
		t.Fatalf("stdout %q, stderr %q", out.String(), errOut.String())
	}
}

func TestStandinRefusesAnotherSession(t *testing.T) {
	out := &syncBuf{}
	for _, token := range []string{"tok", ""} {
		s := &standin{key: standinKey(token), out: [2]io.Writer{out, out}}
		addr := listenLocal(t, s.control)
		c, reply := hello(t, addr, `{"token":"","relays":{"80":"x:1"}}`)
		_, _ = c.Write(frame(1, "forged\n"))
		if !strings.HasPrefix(reply, "error:") || s.target("80") != "" {
			t.Errorf("token %q: reply %q, relay %q", token, reply, s.target("80"))
		}
	}
	if out.String() != "" {
		t.Errorf("wrote %q", out.String())
	}
}

func TestStandinRelayAndProbe(t *testing.T) {
	dev := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		fmt.Fprintf(w, "local %s %s", r.URL.Path, b)
	}))
	defer dev.Close()
	s := &standin{key: standinKey("tok"), http: map[string]bool{"8080": true}}
	addr := listenLocal(t, func(c net.Conn) { s.relayPort("8080", c) })
	probe := func() error {
		req, _ := http.NewRequest("GET", "http://"+addr+"/healthz", nil)
		req.Header.Set("User-Agent", "kube-probe/1.37")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			return errors.New(resp.Status)
		}
		return nil
	}
	if err := probe(); err != nil {
		t.Errorf("no session yet, the pod is healthy all the same: %v", err)
	}
	if _, err := http.Get("http://" + addr + "/x"); err == nil {
		t.Error("a client is not answered in the session's place")
	}
	if err := s.configure(standinHello{Token: "tok", Relays: map[string]string{"8080": dev.Listener.Addr().String()}}); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post("http://"+addr+"/x", "text/plain", strings.NewReader("body"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "local /x body" {
		t.Errorf("got %q", b)
	}
	dev.Close()
	if err := probe(); err != nil {
		t.Errorf("the developer's process is stopped, the pod is not: %v", err)
	}
}

// A server that speaks first (SMTP, MySQL) must not wait for its client.
func TestStandinServerSpeaksFirst(t *testing.T) {
	srv := listenLocal(t, func(c net.Conn) { fmt.Fprintln(c, "220 ready"); c.Close() })
	s := &standin{relays: map[string]string{"25": srv}}
	addr := listenLocal(t, func(c net.Conn) { s.relayPort("25", c) })
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if l, _ := bufio.NewReader(c).ReadString('\n'); l != "220 ready\n" {
		t.Errorf("got %q", l)
	}
}

// A session that reconnects through the same agent keeps the developer's mount.
func TestStandinShareRestartsOnlyOnChange(t *testing.T) {
	n := 0
	s := &standin{key: standinKey("tok"), serveShare: func(standinHello) error { n++; return nil }}
	for _, h := range []standinHello{
		{Token: "tok", User: "u", Pass: "p", Allow: "10.0.0.1"},
		{Token: "tok", User: "u", Pass: "p", Allow: "10.0.0.1", Relays: map[string]string{"1": "a:1"}},
		{Token: "tok", User: "u", Pass: "p", Allow: "10.0.0.2"},
	} {
		if err := s.configure(h); err != nil {
			t.Fatal(err)
		}
	}
	if n != 2 {
		t.Errorf("started %d times, want 2", n)
	}
}

// The probes a stand-in is given instead of the workload's own: the control
// port answers them, and still takes a session's hello.
func TestTheControlPortAnswersProbes(t *testing.T) {
	s := &standin{key: standinKey("tok"), out: [2]io.Writer{io.Discard, io.Discard}}
	addr := listenLocal(t, s.control)
	resp, err := http.Get("http://" + addr + "/health/ready")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("HTTP: %s", resp.Status)
	}

	// As the kubelet's gRPC probe asks, over HTTP/2 with no TLS.
	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	tr := &http.Transport{Protocols: &p}
	defer tr.CloseIdleConnections()
	req, _ := http.NewRequest("POST", "http://"+addr+"/grpc.health.v1.Health/Check", bytes.NewReader(make([]byte, 5)))
	req.Header.Set("Content-Type", "application/grpc")
	resp, err = (&http.Client{Transport: tr, Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(b, []byte{0, 0, 0, 0, 2, 8, 1}) || resp.Trailer.Get("Grpc-Status") != "0" || resp.Header.Get("Content-Type") != "application/grpc" {
		t.Errorf("gRPC: %v, %v, %v", b, resp.Header, resp.Trailer)
	}
	if _, reply := hello(t, addr, `{"token":"tok","relays":{}}`); reply != "ok" {
		t.Errorf("hello: %q", reply)
	}
}
