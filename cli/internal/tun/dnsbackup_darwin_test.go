package tun

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The backup is the one record of what the machine's DNS was before plug. It
// was deleted whether or not scutil had taken the restore, so a restore that
// failed once could never be tried again. It now survives until the restore
// went through. Would have caught: os.Remove after an ignored scutilSet.
func TestTheDNSBackupSurvivesARestoreThatFailed(t *testing.T) {
	savedSet, savedRemove := scutilSet, scutilRemove
	t.Cleanup(func() { scutilSet, scutilRemove = savedSet, savedRemove })
	const key = "State:/Network/Service/TEST/DNS"

	for _, c := range []struct{ name, body string }{
		{"a saved dictionary", key + "\nd.init\nd.add ServerAddresses * 192.0.2.53\n"},
		{"no dictionary to put back", key + "\n"},
	} {
		path := filepath.Join(t.TempDir(), "backup")
		if err := os.WriteFile(path, []byte(c.body), 0o600); err != nil {
			t.Fatal(err)
		}
		refuse := errors.New("scutil: not permitted")
		scutilSet = func(string, string) error { return refuse }
		scutilRemove = func(string) error { return refuse }
		if err := restoreDNSBackup(path); !errors.Is(err, refuse) {
			t.Fatalf("%s: a restore scutil refused was reported as %v", c.name, err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("%s: the backup was deleted although nothing was put back: %v", c.name, err)
		}

		var touched string
		scutilSet = func(k, _ string) error { touched = k; return nil }
		scutilRemove = func(k string) error { touched = k; return nil }
		if err := restoreDNSBackup(path); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if touched != key {
			t.Fatalf("%s: restored %q, want %q", c.name, touched, key)
		}
		if _, err := os.Stat(path); err == nil {
			t.Fatalf("%s: the backup is still there after a restore that went through", c.name)
		}
	}
}
