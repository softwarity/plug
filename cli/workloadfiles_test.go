package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// The end the fix turns on: a variable that names a mounted path is repointed at
// the local copy, so NODE_EXTRA_CA_CERTS resolves without writing the host's
// real /certificates. A variable that does not name a mount is left untouched,
// and one that names a file that was NOT brought over keeps the pod's path and
// is said: repointed, it would name a file that does not exist either.
func TestLocalizeFileEnvRepointsMountPaths(t *testing.T) {
	vars := []string{
		"NODE_EXTRA_CA_CERTS=/certificates/ca.crt",
		"PGSSLROOTCERT=/certificates/ca.crt",
		"PORT=8080",
		"CERT_DIR=/certificates",
		"TLS_KEY=/certificates/tls.key",
	}
	// The local paths are OS-native (a Windows dev machine gets backslashes),
	// so the expectations are built with filepath.Join, not hard-coded slashes.
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "certificates"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "certificates", "ca.crt"), []byte("PEM"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, missing := localizeFileEnv(vars, []string{"/certificates"}, dir)
	want := []string{
		"NODE_EXTRA_CA_CERTS=" + filepath.Join(dir, "/certificates/ca.crt"),
		"PGSSLROOTCERT=" + filepath.Join(dir, "/certificates/ca.crt"),
		"PORT=8080",
		"CERT_DIR=" + filepath.Join(dir, "/certificates"),
		"TLS_KEY=/certificates/tls.key",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
	if !reflect.DeepEqual(missing, []string{"TLS_KEY"}) {
		t.Fatalf("missing = %v, want the variable whose file is not there", missing)
	}
	// A prefix that is not a path boundary must NOT match (/certificates-backup
	// is not under /certificates): the value is left exactly as it was.
	got, _ = localizeFileEnv([]string{"X=/certificates-backup/x"}, []string{"/certificates"}, dir)
	if got[0] != "X=/certificates-backup/x" {
		t.Fatalf("a non-boundary prefix must not be rewritten, got %v", got)
	}
	// No dir (files unavailable) leaves everything as it was.
	if got, _ := localizeFileEnv(vars, []string{"/certificates"}, ""); !reflect.DeepEqual(got, vars) {
		t.Fatalf("no dir must be a no-op, got %v", got)
	}
}

// sandboxTemp points os.MkdirTemp at a directory of this test's own, on
// every OS, so the session directory can be found and is cleaned up.
func sandboxTemp(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("TMP", dir)
	t.Setenv("TEMP", dir)
	return dir
}
