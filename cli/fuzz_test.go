package main

// What an agent answers is acted on, with the privilege plug mounts with: a
// user name goes into the option string of mount(2), a host and a share into a
// UNC path on a command line, a cluster path is joined under the session's
// directory. The agent is whoever answers at the address a profile names, so
// its answers are input like any other. These targets hold the parsers to the
// rule in their own words, restated here rather than asked of the code under
// test: an answer that is accepted is one that can be acted on.
//
// As tests they run their seeds, on every `go test`; CI also lets the engine
// look for a while (ci.yml, "Fuzz").

import (
	"strconv"
	"strings"
	"testing"
	"unicode"
)

// plainToken: letters and digits, and the punctuation a name, an address or a
// share may carry. Nothing a shell, an option list or a path would read.
func plainToken(s, punct string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c > unicode.MaxASCII || !(unicode.IsLetter(c) || unicode.IsDigit(c) || strings.ContainsRune(punct, c)) {
			return false
		}
	}
	return true
}

func assertActable(t *testing.T, from string, r mountReply) {
	t.Helper()
	if !plainToken(r.host, ".-_:") {
		t.Fatalf("host %q accepted from %q", r.host, from)
	}
	if !plainToken(r.share, ".-_") || !plainToken(r.user, ".-_") {
		t.Fatalf("share %q or user %q accepted from %q", r.share, r.user, from)
	}
	if n, err := strconv.Atoi(r.port); err != nil || n < 1 || n > 65535 {
		t.Fatalf("port %q accepted from %q", r.port, from)
	}
	for _, p := range append(append([]string{}, r.files...), r.volumes...) {
		if !strings.HasPrefix(p, "/") {
			t.Fatalf("path %q is not absolute, accepted from %q", p, from)
		}
		for _, el := range strings.Split(p, "/") {
			if el == ".." {
				t.Fatalf("path %q walks out of where it is joined, accepted from %q", p, from)
			}
		}
		for _, c := range p {
			if c < 0x20 || c == 0x7f {
				t.Fatalf("path %q carries a control character, accepted from %q", p, from)
			}
		}
	}
}

var mountReplySeeds = []string{
	"mounted host=plug-mnt-api port=445 share=plug user=plug-1234 file=/etc/certs/ca.crt volume=/data",
	"mounted host=10.0.0.9 port=1445 share=plug user=plug-1",
	"mounted host=fd00::9 port=445 share=plug user=u volume=/data/../../etc",
	"mounted host=h port=445 share=plug user=u,uid=0 volume=/data",
	"mounted host=h/..\\c$ port=445 share=plug user=u",
	"mounted host=h port=0 share=plug user=u",
	"mounted host=h port=445 share=plug user=u file=relative/path",
	"error: unsupported: this agent has no orchestrator access",
	"none",
	"",
}

func FuzzParseMountReply(f *testing.F) {
	for _, s := range mountReplySeeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, line string) {
		r, err := parseMountReply(line)
		if err != nil {
			return
		}
		assertActable(t, line, r)
	})
}

func FuzzParseShareReply(f *testing.F) {
	for _, s := range mountReplySeeds {
		f.Add(s)
		f.Add("# the Secret geo-tls could not be read\n" + s + "\r\n")
	}
	f.Fuzz(func(t *testing.T, out string) {
		r, _, err := parseShareReply(out)
		if err != nil {
			return
		}
		assertActable(t, out, r)
		if len(r.files)+len(r.volumes) == 0 {
			t.Fatalf("a share of nothing accepted from %q", out)
		}
	})
}

// The stand-in's answer becomes a share through shareReply, which is where it
// is held to the same shape.
func FuzzStandinShare(f *testing.F) {
	f.Add("stand-in workload=api port=14450 host=api-standin relay=8080=10.0.0.9:40001 allow=10.0.0.9 share-host=api-standin share-port=445 share=plug file=/etc/certs/ca.crt volume=/data")
	f.Add("stand-in workload=api port=14450 share-host=a,b share-port=445 share=plug volume=/data")
	f.Add("stand-in workload=api port=14450 share-host=h share-port=445 share=plug volume=/../etc")
	f.Add("# a note\nerror: none: no Service \"api\"")
	f.Add("error: unsupported: a bare pod cannot be replaced")
	f.Fuzz(func(t *testing.T, out string) {
		reply, _, err := parseStandinReply(out)
		if err != nil {
			return
		}
		s := &standin{name: "api", reply: reply}
		s.id.pass = "0123456789abcdef0123456789abcdef"
		r, err := s.shareReply()
		if err != nil {
			return
		}
		assertActable(t, out, r)
	})
}

func FuzzParseExpose(f *testing.F) {
	for _, s := range []string{"api:8080:3000", "api:8080:PORT", "a:1:1", "API:80:80", "api:0:1", "api:80:65536", "a-:80:80", "api:80", "api:80:80:80", ":80:80", "api:80:-1"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		spec, err := parseExpose(s)
		if err != nil {
			return
		}
		// A cluster DNS label: what the agent creates a Service or an alias by.
		n := spec.Name
		if n == "" || len(n) > 63 || n[0] < 'a' || n[0] > 'z' || n[len(n)-1] == '-' {
			t.Fatalf("name %q accepted from %q", n, s)
		}
		for _, c := range n {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				t.Fatalf("name %q accepted from %q", n, s)
			}
		}
		if p, err := strconv.Atoi(spec.ClusterPort); err != nil || p < 1 || p > 65535 {
			t.Fatalf("cluster port %q accepted from %q", spec.ClusterPort, s)
		}
		if (spec.LocalPort == "") == (spec.PortVar == "") {
			t.Fatalf("a local port and a variable, or neither, from %q: %+v", s, spec)
		}
		if spec.LocalPort != "" {
			if p, err := strconv.Atoi(spec.LocalPort); err != nil || p < 1 || p > 65535 {
				t.Fatalf("local port %q accepted from %q", spec.LocalPort, s)
			}
		}
	})
}
