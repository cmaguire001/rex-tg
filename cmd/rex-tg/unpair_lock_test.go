package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"rex-tg/internal/store"
)

// holdDaemonLock flocks the lock file in dir and writes pid into it, as a
// running daemon does. The returned file keeps the lock until closed.
func holdDaemonLock(t *testing.T, dir, pid string) *os.File {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(dir, "daemon.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(f, "%s\n", pid); err != nil {
		t.Fatal(err)
	}
	return f
}

func unpairLockEnv(t *testing.T, s *scriptedLaunchd) (*testEnv, *int) {
	t.Helper()
	te := newTestEnv(t)
	seedOwner(t, te)
	te.Runner = s.run
	sleeps := 0
	te.Sleep = func(time.Duration) { sleeps++ }
	return te, &sleeps
}

// An inactive launchd job does not rule out a foreground daemon: it holds
// the instance lock with the old owner in memory, and the process kickstart
// launches then fails with ErrAlreadyRunning. Unpair must not claim success
// while that holder remains.
func TestUnpairForegroundDaemonLockFailsClosed(t *testing.T) {
	s := &scriptedLaunchd{before: "", after: []string{""}}
	te, sleeps := unpairLockEnv(t, s)
	holdDaemonLock(t, te.stateDir(), "424242")
	code := te.run("unpair", "--yes")
	if code == 0 {
		t.Fatalf("exit 0, output %q", te.stdout)
	}
	if out := te.stdout.String(); strings.Contains(out, "can no longer control") || strings.Contains(out, "takes effect now") {
		t.Errorf("claimed success while a foreground daemon holds the lock: %q", out)
	}
	if errOut := te.stderr.String(); !strings.Contains(errOut, "NOT YET IN EFFECT") || !strings.Contains(errOut, "lock") {
		t.Errorf("stderr %q, want a lock warning", errOut)
	}
	if *sleeps == 0 || *sleeps > 200 {
		t.Errorf("slept %d times, want a bounded poll", *sleeps)
	}
	if ownerStored(t, te) {
		t.Error("owner_user_id is still stored after unpair")
	}
}

// The lock file alone proves nothing: a stale pid with no holder must not
// block a confirmed restart.
func TestUnpairStaleLockFileDoesNotBlock(t *testing.T) {
	s := &scriptedLaunchd{before: "", after: []string{"5151"}}
	te, _ := unpairLockEnv(t, s)
	if err := os.WriteFile(filepath.Join(te.stateDir(), "daemon.lock"), []byte("424242\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := te.run("unpair", "--yes"); code != 0 {
		t.Fatalf("exit %d: %s", code, te.stderr)
	}
}

// After a launchd restart the new daemon holds the lock; that holder is
// the restarted process, not the old owner, so success stands.
func TestUnpairLockHeldByNewLaunchdDaemon(t *testing.T) {
	s := &scriptedLaunchd{before: "4242", after: []string{"5151"}}
	te, _ := unpairLockEnv(t, s)
	holdDaemonLock(t, te.stateDir(), "5151")
	if code := te.run("unpair", "--yes"); code != 0 {
		t.Fatalf("exit %d: %s", code, te.stderr)
	}
}

// The launchd pid changing is not enough when the lock is still held by
// the old process (or another foreground one): no success claim.
func TestUnpairLockHeldByOldDaemonAfterPidChange(t *testing.T) {
	s := &scriptedLaunchd{before: "4242", after: []string{"5151"}}
	te, _ := unpairLockEnv(t, s)
	holdDaemonLock(t, te.stateDir(), "4242")
	code := te.run("unpair", "--yes")
	if code == 0 {
		t.Fatalf("exit 0, output %q", te.stdout)
	}
	if errOut := te.stderr.String(); !strings.Contains(errOut, "NOT YET IN EFFECT") || !strings.Contains(errOut, "lock") {
		t.Errorf("stderr %q, want a lock warning", errOut)
	}
}

// A held lock whose pid cannot be read establishes nothing: fail closed.
func TestUnpairLockHolderPidUnreadableFailsClosed(t *testing.T) {
	s := &scriptedLaunchd{before: "", after: []string{"5151"}}
	te, _ := unpairLockEnv(t, s)
	holdDaemonLock(t, te.stateDir(), "soon")
	if code := te.run("unpair", "--yes"); code == 0 {
		t.Fatalf("exit 0, output %q", te.stdout)
	}
}

// With --config, the lock that matters is that config's state directory:
// a foreground daemon there is named in the warning, and the default
// launchd job is still not restarted.
func TestUnpairCustomConfigChecksItsOwnLock(t *testing.T) {
	te := newTestEnv(t)
	customState := filepath.Join(te.home, "custom-state")
	st, err := store.Open(filepath.Join(customState, "rex-tg.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Set(t.Context(), "owner_user_id", "7"); err != nil {
		t.Fatal(err)
	}
	if err := st.Set(t.Context(), "owner_chat_id", "7"); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	holdDaemonLock(t, customState, "424242")
	other := filepath.Join(te.home, "other.toml")
	cfg := fmt.Sprintf("[state]\ndir = %q\n", customState)
	if err := os.WriteFile(other, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	te.Sleep = func(time.Duration) {}
	code := te.run("unpair", "--yes", "--config", other)
	if code == 0 {
		t.Fatalf("exit 0, output %q", te.stdout)
	}
	if errOut := te.stderr.String(); !strings.Contains(errOut, "NOT YET IN EFFECT") ||
		!strings.Contains(errOut, "424242") || !strings.Contains(errOut, "lock") {
		t.Errorf("stderr %q, want the custom config's lock holder named", errOut)
	}
	if calls := strings.Join(te.runner.all(), "\n"); strings.Contains(calls, "launchctl") {
		t.Errorf("restarted the default launchd job for a custom config:\n%s", calls)
	}
}
