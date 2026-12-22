package main

import (
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/softwarity/plug/cli/internal/tun"
	"golang.org/x/term"
)

// The command's output, copied to the log of the workload it stands in for.
//
// What reads a deployed workload's log (an OpenTelemetry collector, Loki,
// kubectl logs) reads the command's there for the length of the session: an
// audit trail written to stdout arrives where it does in production. Lines
// go as they are, with nothing added.
//
// The terminal comes first: it is written before the copy, and the copy never
// makes the command wait. What the cluster cannot take in time is dropped, and
// said once.

// logsPending is how much output waits for a stand-in that is out of reach.
const logsPending = 8 << 20

// logsDrain bounds the wait for the last lines at the end of the session.
const logsDrain = 3 * time.Second

// logFrameMax is well under what the stand-in accepts in one frame.
const logFrameMax = 256 << 10

type logFrame struct {
	stream byte // 1 stdout, 2 stderr
	b      []byte
}

type sessionLog struct {
	to func() (func(), io.Writer) // where a frame goes now, and how to give that up

	mu      sync.Mutex
	more    *sync.Cond
	queue   []logFrame
	pending int
	ended   bool
	dropped bool
	done    chan struct{}
}

func newSessionLog(to func() (func(), io.Writer)) *sessionLog {
	l := &sessionLog{to: to, done: make(chan struct{})}
	l.more = sync.NewCond(&l.mu)
	go l.send()
	return l
}

func (l *sessionLog) add(stream byte, b []byte) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ended {
		return
	}
	if l.pending+len(b) > logsPending {
		if !l.dropped {
			l.dropped = true
			info("WARNING the workload's log is behind your command's output: some of it will be missing there")
		}
		return
	}
	for len(b) > 0 {
		n := min(len(b), logFrameMax)
		l.queue = append(l.queue, logFrame{stream, append([]byte(nil), b[:n]...)})
		l.pending += n
		b = b[n:]
	}
	l.more.Signal()
}

func (l *sessionLog) send() {
	defer close(l.done)
	for {
		l.mu.Lock()
		for len(l.queue) == 0 && !l.ended {
			l.more.Wait()
		}
		if len(l.queue) == 0 {
			l.mu.Unlock()
			return
		}
		f := l.queue[0]
		l.mu.Unlock()
		buf := make([]byte, 5, 5+len(f.b))
		buf[0] = f.stream
		binary.BigEndian.PutUint32(buf[1:], uint32(len(f.b)))
		buf = append(buf, f.b...)
		for {
			drop, w := l.to()
			if w != nil {
				if _, err := w.Write(buf); err == nil {
					break
				}
				drop()
			}
			l.mu.Lock()
			ended := l.ended
			l.mu.Unlock()
			if ended && w == nil {
				return // nobody left to tell
			}
			time.Sleep(100 * time.Millisecond)
		}
		l.mu.Lock()
		l.queue = l.queue[1:]
		l.pending -= len(f.b)
		l.mu.Unlock()
	}
}

// end lets what is queued out, for a bounded time.
func (l *sessionLog) end() {
	l.mu.Lock()
	l.ended = true
	l.more.Signal()
	l.mu.Unlock()
	select {
	case <-l.done:
	case <-time.After(logsDrain):
	}
}

// logStream is one of the command's two outputs: the terminal's, and a copy.
type logStream struct {
	out    io.Writer
	log    *sessionLog
	stream byte
}

func (w logStream) Write(p []byte) (int, error) {
	n, err := w.out.Write(p)
	w.log.add(w.stream, p)
	return n, err
}

var theSessionLog *sessionLog

// startSessionLogs copies the command's output to the first stand-in of this
// process, unless --no-logs, or the command is a shell typed into, which a
// pipe would leave without its prompt.
func startSessionLogs(cfg config, cmdArgs []string) {
	standins.Lock()
	var s *standin
	if len(standins.order) > 0 {
		s = standins.order[0]
	}
	standins.Unlock()
	if s == nil || cfg.noLogs || cfg.sidecar || theSessionLog != nil {
		return
	}
	if term.IsTerminal(int(os.Stdin.Fd())) && interactiveShell(cmdArgs) {
		info("%s: an interactive shell keeps the terminal to itself, so its output is not copied to the workload's log", s.name)
		return
	}
	theSessionLog = newSessionLog(func() (func(), io.Writer) {
		h, c := s.logConn()
		if c == nil {
			return nil, nil
		}
		return func() { s.dropConn(h, c) }, c
	})
	tun.Stdout = logStream{os.Stdout, theSessionLog, 1}
	tun.Stderr = logStream{os.Stderr, theSessionLog, 2}
	info("%s: your command's output is also the workload's log, for what collects it (--no-logs to keep it here)", s.name)
}

// stopSessionLogs lets the last lines out.
func stopSessionLogs() {
	if theSessionLog == nil {
		return
	}
	theSessionLog.end()
	theSessionLog = nil
	tun.Stdout, tun.Stderr = os.Stdout, os.Stderr
}

// interactiveShell: a shell, given nothing to run.
func interactiveShell(cmdArgs []string) bool {
	if len(cmdArgs) == 0 {
		return false
	}
	switch strings.TrimSuffix(strings.ToLower(filepath.Base(cmdArgs[0])), ".exe") {
	case "sh", "bash", "zsh", "fish", "dash", "ksh", "nu", "pwsh", "powershell", "cmd":
	default:
		return false
	}
	for _, a := range cmdArgs[1:] {
		if !strings.HasPrefix(a, "-") || strings.HasPrefix(a, "-c") || strings.EqualFold(a, "-command") || strings.EqualFold(a, "-file") {
			return false
		}
	}
	return true
}
