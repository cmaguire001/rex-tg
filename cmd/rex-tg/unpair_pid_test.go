package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// scriptedLaunchd answers launchctl print with a pid sequence: the pid
// before kickstart, then one entry per poll after it. An empty entry
// means the job has no running process.
type scriptedLaunchd struct {
	before string
	after  []string
	// failPolls makes that many polls after kickstart return an error
	// before the pid sequence starts; -1 fails every poll.
	failPolls int
	kicked    bool
	polls     int
}

func (s *scriptedLaunchd) run(_ context.Context, _ string, args ...string) ([]byte, error) {
	if len(args) > 0 && args[0] == "kickstart" {
		s.kicked = true
		return nil, nil
	}
	pid := s.before
	if s.kicked {
		i := s.polls
		s.polls++
		if s.failPolls < 0 || i < s.failPolls {
			return []byte("launchctl: transient failure\n"), fmt.Errorf("exit status 1")
		}
		i -= s.failPolls
		if i < len(s.after) {
			pid = s.after[i]
		} else if len(s.after) > 0 {
			pid = s.after[len(s.after)-1]
		}
	}
	switch pid {
	case "malformed":
		return []byte("garbage with no fields\n"), nil
	case "running-nopid":
		return []byte("local.rex-tg = {\n\tstate = running\n}\n"), nil
	case "badpid":
		return []byte("local.rex-tg = {\n\tstate = running\n\tpid = soon\n}\n"), nil
	case "":
		return []byte("local.rex-tg = {\n\tstate = not running\n}\n"), nil
	}
	return []byte(fmt.Sprintf("local.rex-tg = {\n\tstate = running\n\tpid = %s\n}\n", pid)), nil
}

func unpairWithLaunchd(t *testing.T, s *scriptedLaunchd) (*testEnv, int, *int) {
	t.Helper()
	te := newTestEnv(t)
	seedOwner(t, te)
	te.Runner = s.run
	sleeps := 0
	te.Sleep = func(time.Duration) { sleeps++ }
	code := te.run("unpair", "--yes")
	return te, code, &sleeps
}

// Success is claimed only once the old daemon process is gone: a
// typing worker in that process holds the old owner in memory, and
// kickstart returning does not prove it exited.
func TestUnpairWaitsForOldDaemonExit(t *testing.T) {
	s := &scriptedLaunchd{before: "4242", after: []string{"4242", "4242", "5151"}}
	te, code, _ := unpairWithLaunchd(t, s)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, te.stderr)
	}
	if s.polls != 3 {
		t.Errorf("polled %d times, want 3 (until the pid changed)", s.polls)
	}
	if out := te.stdout.String(); !strings.Contains(out, "can no longer control") {
		t.Errorf("output %q", out)
	}
}

// The old process disappearing without a replacement yet also
// confirms the revocation: nothing holds the old owner in memory.
func TestUnpairOldDaemonGone(t *testing.T) {
	s := &scriptedLaunchd{before: "4242", after: []string{""}}
	_, code, _ := unpairWithLaunchd(t, s)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
}

// A job loaded but not running has no old worker to wait for.
func TestUnpairDaemonNotRunning(t *testing.T) {
	s := &scriptedLaunchd{before: "", after: []string{"5151"}}
	_, code, _ := unpairWithLaunchd(t, s)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if s.polls != 0 {
		t.Errorf("polled %d times with no old process, want 0", s.polls)
	}
}

// If the old process never exits, unpair must not claim success: it
// warns the revocation is not yet in effect and exits non-zero,
// after a bounded number of polls.
func TestUnpairOldDaemonNeverExits(t *testing.T) {
	s := &scriptedLaunchd{before: "4242", after: []string{"4242"}}
	te, code, sleeps := unpairWithLaunchd(t, s)
	if code == 0 {
		t.Fatalf("exit 0, output %q", te.stdout)
	}
	if out := te.stdout.String(); strings.Contains(out, "can no longer control") {
		t.Errorf("claimed success while the old daemon still runs: %q", out)
	}
	if errOut := te.stderr.String(); !strings.Contains(errOut, "NOT YET IN EFFECT") {
		t.Errorf("stderr %q", errOut)
	}
	if *sleeps == 0 || *sleeps > 200 {
		t.Errorf("slept %d times, want a bounded poll", *sleeps)
	}
	if ownerStored(t, te) {
		t.Error("owner_user_id is still stored after unpair")
	}
}

// A failed poll confirms nothing: a transient launchctl error must
// not be read as the old daemon being gone. Polling continues until
// the pid actually changes.
func TestUnpairTransientPollErrorKeepsWaiting(t *testing.T) {
	s := &scriptedLaunchd{before: "4242", after: []string{"4242", "5151"}, failPolls: 2}
	te, code, _ := unpairWithLaunchd(t, s)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, te.stderr)
	}
	if s.polls != 4 {
		t.Errorf("polled %d times, want 4 (2 errors, old pid, new pid)", s.polls)
	}
}

// If every poll fails, unpair fails closed: warning, non-zero exit,
// no success claim, bounded polls.
func TestUnpairPersistentPollErrorFailsClosed(t *testing.T) {
	s := &scriptedLaunchd{before: "4242", failPolls: -1}
	te, code, sleeps := unpairWithLaunchd(t, s)
	if code == 0 {
		t.Fatalf("exit 0, output %q", te.stdout)
	}
	if out := te.stdout.String(); strings.Contains(out, "can no longer control") {
		t.Errorf("claimed success without confirming the old daemon exited: %q", out)
	}
	if *sleeps == 0 || *sleeps > 200 {
		t.Errorf("slept %d times, want a bounded poll", *sleeps)
	}
}

// Missing or malformed launchctl output must never read as "the old
// daemon exited": only an explicit not-running state or a different
// valid pid confirms it.
func TestUnpairMalformedLaunchctlOutputFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name string
		s    *scriptedLaunchd
	}{
		{"malformed before kickstart", &scriptedLaunchd{before: "malformed", after: []string{"5151"}}},
		{"running without pid before", &scriptedLaunchd{before: "running-nopid", after: []string{"5151"}}},
		{"non-numeric pid before", &scriptedLaunchd{before: "badpid", after: []string{"5151"}}},
		{"malformed polls", &scriptedLaunchd{before: "4242", after: []string{"malformed"}}},
		{"running without pid polls", &scriptedLaunchd{before: "4242", after: []string{"running-nopid"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			te, code, _ := unpairWithLaunchd(t, tc.s)
			if code == 0 {
				t.Fatalf("exit 0, output %q", te.stdout)
			}
			if out := te.stdout.String(); strings.Contains(out, "can no longer control") {
				t.Errorf("claimed success on malformed launchctl output: %q", out)
			}
			if errOut := te.stderr.String(); !strings.Contains(errOut, "NOT YET IN EFFECT") {
				t.Errorf("stderr %q", errOut)
			}
		})
	}
	// Malformed polls followed by a real pid change still confirm.
	s := &scriptedLaunchd{before: "4242", after: []string{"malformed", "running-nopid", "5151"}}
	if _, code, _ := unpairWithLaunchd(t, s); code != 0 {
		t.Fatalf("exit %d after malformed polls then pid change", code)
	}
	if s.polls != 3 {
		t.Errorf("polled %d times, want 3", s.polls)
	}
}

// Cancelling the command (Ctrl-C) while polling must fail closed,
// not confirm: the old daemon may still be running.
func TestUnpairCancelledPollFailsClosed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &scriptedLaunchd{before: "4242", after: []string{"4242"}}
	te := newTestEnv(t)
	seedOwner(t, te)
	polls := 0
	te.Runner = func(c context.Context, name string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "kickstart" {
			s.kicked = true
			cancel()
			return nil, nil
		}
		if s.kicked {
			polls++
			return nil, c.Err()
		}
		return s.run(c, name, args...)
	}
	sleeps := 0
	te.Sleep = func(time.Duration) { sleeps++ }
	code := run(ctx, []string{"unpair", "--yes"}, te.Env)
	if code == 0 {
		t.Fatalf("exit 0 after cancellation, output %q", te.stdout)
	}
	if out := te.stdout.String(); strings.Contains(out, "can no longer control") {
		t.Errorf("claimed success after cancellation: %q", out)
	}
	if sleeps > 2 {
		t.Errorf("slept %d times after cancellation, want prompt exit", sleeps)
	}
	_ = polls
}
