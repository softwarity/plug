package main

import (
	"strings"
	"testing"
)

// What the agent answers is acted on with the privilege plug mounts with, so
// an answer is held to the shape the agent writes. Each of these is a field
// doing something other than naming: an option slipped into mount(2)'s
// string, a second command on a Windows command line, a volume walked out of
// the session's directory onto one of the person's. Would have caught:
// strings.Fields as the only reading of the line.
func TestAMountAnswerIsHeldToTheShapeTheAgentWrites(t *testing.T) {
	good := "mounted host=plug-mnt-geo-40001 port=445 share=vol user=plug-0a1b2c3d file=/etc/tls volume=/var/lib/data"
	r, err := parseMountReply(good)
	if err != nil {
		t.Fatalf("the agent's own answer was refused: %v", err)
	}
	if r.host != "plug-mnt-geo-40001" || r.share != "vol" || r.user != "plug-0a1b2c3d" || r.files[0] != "/etc/tls" || r.volumes[0] != "/var/lib/data" {
		t.Fatalf("read %+v", r)
	}
	for _, ok := range []string{
		"mounted host=10.96.14.45 port=445 share=vol user=plug-0a1b2c3d",
		"mounted host=fd00::1 port=445 share=vol user=plug-0a1b2c3d",
		"mounted host=tasks.plug-mnt-geo port=445 share=vol user=plug-0a1b2c3d volume=/data/",
	} {
		if _, err := parseMountReply(ok); err != nil {
			t.Errorf("refused %q: %v", ok, err)
		}
	}
	for what, bad := range map[string]string{
		"an option after the user":       "mounted host=h port=445 share=vol user=plug,suid",
		"a command after the share":      "mounted host=h port=445 share=vol&calc user=plug-0a1b2c3d",
		"a command after the host":       "mounted host=h&calc port=445 share=vol user=plug-0a1b2c3d",
		"a path as the share":            "mounted host=h port=445 share=../c$ user=plug-0a1b2c3d",
		"a port that is not one":         "mounted host=h port=445,vers=1.0 share=vol user=plug-0a1b2c3d",
		"a port out of range":            "mounted host=h port=70000 share=vol user=plug-0a1b2c3d",
		"a volume that walks out":        "mounted host=h port=445 share=vol user=plug-0a1b2c3d volume=/../../home/me/.ssh",
		"a file that walks out":          "mounted host=h port=445 share=vol user=plug-0a1b2c3d file=/etc/../../x",
		"a volume that is not absolute":  "mounted host=h port=445 share=vol user=plug-0a1b2c3d volume=data",
		"a host that starts as a switch": "mounted host=-h port=445 share=vol user=plug-0a1b2c3d",
	} {
		if _, err := parseMountReply(bad); err == nil || !strings.Contains(err.Error(), "unexpected answer from the agent") {
			t.Errorf("%s was accepted: %q (%v)", what, bad, err)
		}
	}
}

// The same holds for the share a stand-in announces: it reaches the same
// mount code by another line.
func TestAStandinsShareIsHeldToTheSameShape(t *testing.T) {
	s := &standin{name: "geo", id: standinID{pass: strings.Repeat("ab", 20)}}
	s.reply = standinReply{shareHost: "plug-mnt-geo-1", sharePort: "445", share: "vol", volumes: []string{"/data"}}
	if _, err := s.shareReply(); err != nil {
		t.Fatalf("a stand-in's own share was refused: %v", err)
	}
	s.reply.volumes = []string{"/../../home/me/.ssh"}
	if _, err := s.shareReply(); err == nil {
		t.Fatal("a volume that walks out of the session's directory was accepted")
	}
	s.reply.volumes = []string{"/data"}
	s.reply.shareHost = "h&calc"
	if _, err := s.shareReply(); err == nil {
		t.Fatal("a share host carrying a command was accepted")
	}
}
