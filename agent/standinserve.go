package agent

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The stand-in's process (standin.go): what runs in the workload's container
// for the length of a session.
//
// What it relays to is not in its pod's spec: the agent hands out new ports
// after a restart, and a spec that named them would restart the pod at every
// reconnection. The session tells it instead, over its control port, and the
// same connection then carries the output of the developer's process. A pod
// restarted in the middle of a session (an image released, a node drained) is
// told again when the session finds it.
//
// Its stdout and stderr carry that output and NOTHING else once it serves: a
// collector reads them as the workload's.

const (
	standinPortsEnv = standinEnvPrefix + "PORTS" // the container ports to relay, space separated
	standinHTTPEnv  = standinEnvPrefix + "HTTP"  // those of them a plain HTTP probe asks
	standinShareEnv = standinEnvPrefix + "SHARE" // set when the pod mounts the workload's share
	standinOwnerEnv = standinEnvPrefix + "OWNER" // the share's first data volume (smbOwnerOfEnv)
	standinUserEnv  = standinEnvPrefix + "USER"  // uid[:gid] the share is served as, on Docker

	// standinHelloWait is how long a connection to the control port may take to
	// say who it is: a kubelet's TCP probe says nothing and leaves.
	standinHelloWait = 10 * time.Second
	standinHelloMax  = 64 << 10
	standinLastLines = 3 * time.Second
	standinShareWait = 5 * time.Second
	standinFrameMax  = 1 << 20
)

// standinRemoveWait is how long a container's log outlives its session on plain
// Docker, where it goes with the container.
var standinRemoveWait = time.Second

// standinHello is the first line a session sends on the control port.
type standinHello struct {
	Token  string            `json:"token"`
	Relays map[string]string `json:"relays"` // container port -> address
	User   string            `json:"user,omitempty"`
	Pass   string            `json:"pass,omitempty"`
	Allow  string            `json:"allow,omitempty"`
}

type standin struct {
	key  string // standinKey of the session's token
	http map[string]bool
	out  [2]io.Writer // stdout, stderr
	// serveShare (re)starts the file server for a hello; nil without a share.
	serveShare func(standinHello) error

	mu     sync.Mutex
	relays map[string]string
	share  string // what the file server runs with
}

func (s *standin) target(port string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.relays[port]
}

// configure takes a session's hello: where to relay, and the share.
func (s *standin) configure(h standinHello) error {
	if told := standinKey(h.Token); s.key == "" || subtle.ConstantTimeCompare([]byte(told), []byte(s.key)) != 1 {
		return errors.New("this stand-in belongs to another session")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Added to what is known, not in its place: two names of one session may
	// lead to this workload, each with its own ports, and a --dockerrun's second
	// process names none.
	if s.relays == nil {
		s.relays = map[string]string{}
	}
	for port, to := range h.Relays {
		s.relays[port] = to
	}
	if s.serveShare == nil || h.User == "" {
		return nil
	}
	// The same credential for the same agent: the server stays, and the
	// developer's mount with it.
	if key := h.User + "\n" + h.Pass + "\n" + h.Allow; key != s.share {
		if err := s.serveShare(h); err != nil {
			return fmt.Errorf("serving the workload's files: %v", err)
		}
		s.share = key
	}
	return nil
}

// control answers one connection: the hello, then the frames of the
// developer's output, each a stream number (1 stdout, 2 stderr), a length on
// four bytes, and the bytes.
func (s *standin) control(c net.Conn) {
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(standinHelloWait))
	br := bufio.NewReader(c)
	line, err := readLine(br, standinHelloMax)
	if err != nil {
		return
	}
	if isHTTPRequest(line) {
		answerProbe(c, io.MultiReader(bytes.NewReader(line), br))
		return
	}
	var h standinHello
	if err := json.Unmarshal(line, &h); err != nil {
		fmt.Fprintln(c, "error: not a hello")
		return
	}
	if err := s.configure(h); err != nil {
		fmt.Fprintln(c, "error: "+err.Error())
		return
	}
	if _, err := fmt.Fprintln(c, "ok"); err != nil {
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	var head [5]byte
	for {
		if _, err := io.ReadFull(br, head[:]); err != nil {
			return
		}
		n := binary.BigEndian.Uint32(head[1:])
		if head[0] < 1 || head[0] > 2 || n > standinFrameMax {
			return
		}
		if _, err := io.CopyN(s.out[head[0]-1], br, int64(n)); err != nil {
			return
		}
	}
}

// isHTTPRequest tells a request line, HTTP/2's preface included, from a hello.
func isHTTPRequest(line []byte) bool {
	return bytes.Contains(line, []byte(" HTTP/1.")) && line[0] != '{' || bytes.HasPrefix(line, []byte("PRI * HTTP/2.0"))
}

// answerProbe answers the kubelet on a connection of which r is what was sent:
// an HTTP probe with 200, a gRPC one, which is HTTP/2, with SERVING.
func answerProbe(c net.Conn, r io.Reader) {
	var p http.Protocols
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(true)
	srv := &http.Server{Protocols: &p, ReadTimeout: standinHelloWait, IdleTimeout: standinHelloWait,
		ErrorLog: log.New(io.Discard, "", 0), Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.ProtoMajor < 2 {
				w.Header().Set("Connection", "close")
				return
			}
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Trailer", "Grpc-Status")
			// A message not compressed, two bytes long: field 1, SERVING.
			_, _ = w.Write([]byte{0, 0, 0, 0, 2, 0x08, 0x01})
			w.Header().Set("Grpc-Status", "0")
		})}
	done := make(chan struct{})
	_ = srv.Serve(&oneConn{c: &readConn{Conn: c, r: r, done: done}, done: done})
}

// readConn is a connection whose first bytes were read already.
type readConn struct {
	net.Conn
	r    io.Reader
	once sync.Once
	done chan struct{}
}

func (c *readConn) Read(b []byte) (int, error) { return c.r.Read(b) }
func (c *readConn) Close() error {
	defer c.once.Do(func() { close(c.done) })
	return c.Conn.Close()
}

// oneConn is a listener that accepts one connection, and ends with it.
type oneConn struct {
	c    net.Conn
	done chan struct{}
}

func (l *oneConn) Accept() (net.Conn, error) {
	if c := l.c; c != nil {
		l.c = nil
		return c, nil
	}
	<-l.done
	return nil, net.ErrClosed
}
func (l *oneConn) Close() error   { return nil }
func (l *oneConn) Addr() net.Addr { return &net.TCPAddr{} }

func readLine(br *bufio.Reader, max int) ([]byte, error) {
	var line []byte
	for {
		part, err := br.ReadSlice('\n')
		line = append(line, part...)
		if len(line) > max {
			return nil, errors.New("line too long")
		}
		if err == nil {
			return line, nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return nil, err
		}
	}
}

// kubeletRequest tells the kubelet's plain HTTP probe from a client's request.
func kubeletRequest(b []byte) bool {
	head, _, _ := bytes.Cut(b, []byte("\r\n\r\n"))
	return bytes.Contains(head, []byte("\r\nUser-Agent: kube-probe/"))
}

// relayPort carries one connection to a workload port over to the session. The
// kubelet's probe is answered here: the pod is healthy as long as the stand-in
// is, and one killed because the developer's process is stopped at a
// breakpoint would take the name down with it. Only a port an HTTP probe asks
// is read before it is relayed, so a protocol where the server speaks first
// is never waited on.
func (s *standin) relayPort(port string, c net.Conn) {
	var first []byte
	if s.http[port] {
		buf := make([]byte, 16<<10)
		n, err := c.Read(buf)
		if err != nil {
			c.Close()
			return
		}
		first = buf[:n]
		if kubeletRequest(first) {
			_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
			c.Close()
			return
		}
	}
	target := s.target(port)
	if target == "" {
		c.Close()
		return
	}
	t, err := net.DialTimeout("tcp", target, 5*time.Second)
	if err != nil {
		c.Close()
		return
	}
	if len(first) > 0 {
		if _, err := t.Write(first); err != nil {
			t.Close()
			c.Close()
			return
		}
	}
	relay(c, t)
}

// acceptAll hands every connection of ln to f, riding out the transient
// failures of Accept as a signpost does. It returns when ln is gone.
func acceptAll(ln net.Listener, f func(net.Conn)) error {
	fails := 0
	for {
		c, err := ln.Accept()
		if err != nil {
			if fails++; errors.Is(err, net.ErrClosed) || fails > signpostAcceptRetries {
				return err
			}
			time.Sleep(signpostAcceptBackoff)
			continue
		}
		fails = 0
		go f(c)
	}
}

// shareServer runs mount-serve as a process of its own: it may change user for
// good (a root one becomes the volume's owner), and its log is not the
// workload's.
type shareServer struct {
	bin  string
	stop func()
}

func (p *shareServer) serve(h standinHello) error {
	if p.stop != nil {
		p.stop()
	}
	ctx, cancel := context.WithCancel(context.Background())
	run := func() *exec.Cmd {
		cmd := exec.CommandContext(ctx, p.bin, "mount-serve")
		cmd.Env = append(os.Environ(), smbUserEnv+"="+h.User, smbPassEnv+"="+h.Pass, smbAllowEnv+"="+strings.ReplaceAll(h.Allow, ",", " "),
			smbRootEnv+"="+liveRoot, smbOwnerOfEnv+"="+os.Getenv(standinOwnerEnv), smbRefusedEnv+"="+plugBinDir+"/mount-refused")
		if uid, gid, ok := standinUser(os.Getenv(standinUserEnv)); ok && os.Getuid() == 0 {
			cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: gid}}
		}
		return cmd
	}
	cmd := run()
	// Its log is nobody's here; what it says when it does not start is the
	// session's to read. The end of it, and no more: it writes a line for each
	// connection it refuses, for as long as the stand-in lives.
	said := &tailWriter{max: 16 << 10}
	cmd.Stdout, cmd.Stderr = said, said
	if err := cmd.Start(); err != nil {
		cancel()
		return err
	}
	first := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			_ = cmd.Wait()
			if i == 0 {
				close(first)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
			cmd = run()
			if cmd.Start() != nil {
				return
			}
		}
	}()
	p.stop = func() { cancel(); <-done }
	for end := time.Now().Add(standinShareWait); time.Now().Before(end); {
		select {
		case <-first:
			p.stop()
			p.stop = nil
			return fmt.Errorf("the file server did not start: %s", strings.TrimSpace(said.String()))
		case <-time.After(20 * time.Millisecond):
		}
		if c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(smbListenPort)), time.Second); err == nil {
			c.Close()
			return nil
		}
	}
	return nil // slow rather than broken: the session waits for it on its own
}

// standinUser reads uid[:gid]; a gid left out is the uid's number.
func standinUser(s string) (uid, gid uint32, ok bool) {
	u, g, both := strings.Cut(s, ":")
	n, err := strconv.ParseUint(u, 10, 32)
	if err != nil {
		return 0, 0, false
	}
	if !both {
		return uint32(n), uint32(n), true
	}
	m, err := strconv.ParseUint(g, 10, 32)
	return uint32(n), uint32(m), err == nil
}

// standinMain is the argv mode. Whatever follows is the workload's own args.
func standinMain() {
	s := &standin{key: standinKeyGiven(os.Getenv), http: map[string]bool{}, out: [2]io.Writer{os.Stdout, os.Stderr}}
	for _, p := range strings.Fields(os.Getenv(standinHTTPEnv)) {
		s.http[p] = true
	}
	if os.Getenv(standinShareEnv) != "" {
		self, err := os.Executable()
		if err != nil {
			self = helperBinary
		}
		s.serveShare = (&shareServer{bin: self}).serve
	}
	listen := func(port string, f func(net.Conn)) {
		ln, err := net.Listen("tcp", ":"+port)
		if err != nil {
			fatal("plug-agent stand-in: %v", err)
		}
		go func() {
			defer exitOnVerbExit()
			fatal("plug-agent stand-in: :%s stopped accepting: %v", port, acceptAll(ln, f))
		}()
	}
	for _, p := range strings.Fields(os.Getenv(standinPortsEnv)) {
		listen(p, func(c net.Conn) { s.relayPort(p, c) })
	}
	listen(strconv.Itoa(standinCtlPort), s.control)
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, os.Interrupt)
	<-stop
	// The log of a pod that is gone goes with it: a collector is left the time
	// to read the last lines.
	time.Sleep(standinLastLines)
}
