package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Windows reaches a share by its name, and asks for it once: a first answer
// that says the name does not exist must not end the mount.
func TestAwaitName(t *testing.T) {
	asked, forgot := 0, 0
	absentUntil := func(n int) func(context.Context, string) ([]string, error) {
		asked, forgot = 0, 0
		return func(_ context.Context, name string) ([]string, error) {
			if asked++; asked < n {
				return nil, errors.New("no such host")
			}
			return []string{"198.18.0.7"}, nil
		}
	}
	forget := func() { forgot++ }
	if waited, err := awaitName(absentUntil(1), forget, "plug-mnt-x", time.Second, time.Millisecond); err != nil || waited != 0 || forgot != 0 {
		t.Errorf("there at once: waited %s, %v, forgot %d", waited, err, forgot)
	}
	if waited, err := awaitName(absentUntil(3), forget, "plug-mnt-x", 5*time.Second, time.Millisecond); err != nil || waited == 0 || forgot != 2 {
		t.Errorf("absent twice: waited %s, %v, forgot %d", waited, err, forgot)
	}
	if _, err := awaitName(absentUntil(1<<30), forget, "plug-mnt-x", 20*time.Millisecond, time.Millisecond); err == nil {
		t.Error("a name that never comes must be an error")
	}
}
