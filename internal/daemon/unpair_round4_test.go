package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"rex-tg/internal/agents"
	"rex-tg/internal/automation"
	"rex-tg/internal/inbound"
	"rex-tg/internal/registry"
	"rex-tg/internal/rex"
	"rex-tg/internal/sender"
	"rex-tg/internal/store"
	"rex-tg/internal/telegram"
	"rex-tg/internal/telegram/tgtest"
)

// round4Fixture is a renameFixture whose pane accepts typing, with one
// inbound row already in the typing state and owner 1 paired in the store.
func round4Fixture(t *testing.T) (*renameFixture, *targetRex) {
	t.Helper()
	f := newRenameFixture(t, false, false)
	r := &targetRex{pane: f.pane}
	f.d.rx = r
	f.d.reg = registry.New(f.d.st, nil, registry.Options{})
	f.d.ownerUser, f.d.ownerChat = 1, 1
	for k, v := range map[string]string{"owner_user_id": "1", "owner_chat_id": "1", ownerEpochKV: "0"} {
		if err := f.d.st.Set(f.d.ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.d.st.InsertInbound(f.d.ctx, store.Inbound{
		UpdateID: 200, ChatID: f.th.ChatID, MessageThreadID: f.th.MessageThreadID,
		FromID: 1, Kind: "text", Body: "do the thing", ThreadID: f.th.ID,
		State: store.InboundQueued, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	started, err := f.d.st.SetInboundStateIf(f.d.ctx, 200, store.InboundTyping, "", time.Now(), store.InboundQueued)
	if err != nil || !started {
		t.Fatalf("typing transition = %v, %v", started, err)
	}
	return f, r
}

// The delivery worker can still be waiting for the pane lock after the
// typing transition when unpair refuses the row. When the lock frees
// before the daemon stops, the worker must recheck the row and issue
// neither the paste nor Enter: neither had reached Rex at revocation.
func TestUnpairWhileWaitingForPaneLockDispatchesNothing(t *testing.T) {
	f, r := round4Fixture(t)
	unlock := f.d.lockPaneInput(f.pane.Session, f.pane.Block)
	done := make(chan error, 1)
	go func() {
		done <- f.d.typeInto(f.d.ctx, f.th.ID, 200, f.pane, "do the thing", 0, "enter", false, false, false)
	}()
	if _, err := Unpair(f.d.ctx, f.d.st); err != nil {
		t.Fatal(err)
	}
	unlock()
	if err := <-done; !errors.Is(err, errRevokedBefore) {
		t.Fatalf("typeInto after unpair = %v, want errRevokedBefore", err)
	}
	if r.pastes != 0 || r.keys != 0 {
		t.Fatalf("pastes %d, keys %d; want 0, 0", r.pastes, r.keys)
	}
	in, ok, err := f.d.st.InboundByID(f.d.ctx, 200)
	if err != nil || !ok || in.State != store.InboundRefused {
		t.Fatalf("row = %+v, %v, %v; want refused", in, ok, err)
	}
	if qs, err := f.d.st.QueuedInbound(f.d.ctx, f.th.ID); err != nil || len(qs) != 0 {
		t.Fatalf("queued after unpair = %+v, %v; want none (same-account re-pair stays ineligible)", qs, err)
	}
}

// Negative control: a row still typing pastes and submits as before.
func TestTypingRowStillDispatches(t *testing.T) {
	f, r := round4Fixture(t)
	if err := f.d.typeInto(f.d.ctx, f.th.ID, 200, f.pane, "do the thing", 0, "enter", false, false, false); err != nil {
		t.Fatal(err)
	}
	if r.pastes != 1 || r.keys != 1 {
		t.Fatalf("pastes %d, keys %d; want 1, 1", r.pastes, r.keys)
	}
}

// Revocation landing after the paste but before Enter must stop Enter:
// the submit check re-reads the row too.
func TestUnpairAfterPasteStopsSubmit(t *testing.T) {
	f, r := round4Fixture(t)
	r.paste = func() {
		if _, err := Unpair(f.d.ctx, f.d.st); err != nil {
			t.Error(err)
		}
	}
	if err := f.d.typeInto(f.d.ctx, f.th.ID, 200, f.pane, "do the thing", 0, "enter", false, false, false); !errors.Is(err, errRevokedAfter) {
		t.Fatalf("typeInto = %v, want errRevokedAfter", err)
	}
	if r.pastes != 1 || r.keys != 0 {
		t.Fatalf("pastes %d, keys %d; want 1, 0", r.pastes, r.keys)
	}
}

// The revoked outcome must not be rewritten by the completion handler:
// no requeue, no unknown, the row stays refused/unpaired.
func TestOnTypedRevokedLeavesRowRefused(t *testing.T) {
	f, _ := round4Fixture(t)
	if _, err := Unpair(f.d.ctx, f.d.st); err != nil {
		t.Fatal(err)
	}
	f.d.delivering = map[int64]*delivery{}
	f.d.busy = map[int64]bool{}
	f.d.dirty = map[int64]bool{}
	f.d.actions = map[int64]inbound.Action{}
	in, _, err := f.d.st.InboundByID(f.d.ctx, 200)
	if err != nil {
		t.Fatal(err)
	}
	f.d.onTyped(evTyped{thread: f.th.ID, in: in, err: errRevokedBefore})
	got, _, err := f.d.st.InboundByID(f.d.ctx, 200)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != store.InboundRefused || got.Reason != "unpaired" {
		t.Fatalf("row = %q/%q, want refused/unpaired", got.State, got.Reason)
	}
}

// A store read error in the dispatch check fails closed: no paste, no
// Enter, and the outcome is the retryable check failure, not a dispatch.
func TestDeliveryCheckStoreErrorFailsClosed(t *testing.T) {
	f, r := round4Fixture(t)
	if err := f.d.st.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.d.deliveryCheck(f.d.ctx, f.th.ID, 200, f.pane); !errors.Is(err, errRetryBefore) {
		t.Fatalf("deliveryCheck with closed store = %v, want errRetryBefore", err)
	}
	if r.pastes != 0 || r.keys != 0 {
		t.Fatalf("pastes %d, keys %d; want 0, 0", r.pastes, r.keys)
	}
}

// I3: a live command (no inbound row) authorized from the in-memory
// owner must not dispatch after the unpair transaction commits, even
// while the old daemon is still alive. deliveryCheck is the shared
// gate for /key, alert answers, and recreate's binding check.
func TestLiveCommandCheckAfterUnpairRevoked(t *testing.T) {
	f, r := round4Fixture(t)
	if err := f.d.deliveryCheck(f.d.ctx, f.th.ID, 0, f.pane); err != nil {
		t.Fatalf("paired live check = %v, want nil (negative control)", err)
	}
	if _, err := Unpair(f.d.ctx, f.d.st); err != nil {
		t.Fatal(err)
	}
	// In-memory owner is still the old owner: the daemon has not restarted.
	if err := f.d.deliveryCheck(f.d.ctx, f.th.ID, 0, f.pane); !errors.Is(err, errRevokedBefore) {
		t.Fatalf("live check after unpair = %v, want errRevokedBefore", err)
	}
	if r.pastes != 0 || r.keys != 0 {
		t.Fatalf("pastes %d, keys %d; want 0, 0", r.pastes, r.keys)
	}
}

// I3 safeKey gate: safeKey is the default check for the vim-settle
// wrappers, and it must fail for a stale daemon whose owner was
// unpaired, so no settle key is dispatched. (The /interrupt command
// itself presses keys through keysCommand's deliveryCheck closure,
// covered by TestLiveCommandCheckAfterUnpairRevoked.)
func TestSafeKeyAfterUnpairRevoked(t *testing.T) {
	f, r := round4Fixture(t)
	if err := f.d.safeKey(f.d.ctx, f.pane); err != nil {
		t.Fatalf("paired safeKey = %v, want nil (negative control)", err)
	}
	if _, err := Unpair(f.d.ctx, f.d.st); err != nil {
		t.Fatal(err)
	}
	// In-memory owner is still the old owner: the daemon has not restarted.
	if err := f.d.safeKey(f.d.ctx, f.pane); !errors.Is(err, errRevokedBefore) {
		t.Fatalf("safeKey after unpair = %v, want errRevokedBefore", err)
	}
	if r.pastes != 0 || r.keys != 0 {
		t.Fatalf("pastes %d, keys %d; want 0, 0", r.pastes, r.keys)
	}
}

// I3 intake: a new command from the old owner arriving after the
// unpair commit is not from the owner any more, and restoring the
// same account in the store (same-account re-pair) does not revive
// this daemon's stale authorization.
func TestFromOwnerAfterUnpairAndSameRepair(t *testing.T) {
	f, _ := round4Fixture(t)
	from := &telegram.User{ID: 1}
	if !f.d.fromOwner(from, 1) {
		t.Fatal("paired owner rejected (negative control)")
	}
	if _, err := Unpair(f.d.ctx, f.d.st); err != nil {
		t.Fatal(err)
	}
	if f.d.fromOwner(from, 1) {
		t.Fatal("old owner accepted after unpair commit")
	}
	for k, v := range map[string]string{"owner_user_id": "1", "owner_chat_id": "1"} {
		if err := f.d.st.Set(f.d.ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}
	if f.d.fromOwner(from, 1) {
		t.Fatal("stale daemon authorization revived by same-account re-pair")
	}
	if err := f.d.deliveryCheck(f.d.ctx, f.th.ID, 0, f.pane); !errors.Is(err, errRevokedBefore) {
		t.Fatalf("live check after same-account re-pair = %v, want errRevokedBefore", err)
	}
}

// Startup answers, /new launches, queued producers, and automation
// execution share the owner recheck: none may dispatch after unpair.
func TestStartupSafeAfterUnpairRevoked(t *testing.T) {
	f, _ := round4Fixture(t)
	f.d.rules = registry.Rules{PiArgv0: []string{"pi"}}
	st := rex.Started{SessionID: f.pane.Session, BlockID: f.pane.Block}
	if err := f.d.startupSafe(f.d.ctx, st, agents.Pi, f.pane.PID); err != nil {
		t.Fatalf("paired startup check = %v, want nil (negative control)", err)
	}
	if _, err := Unpair(f.d.ctx, f.d.st); err != nil {
		t.Fatal(err)
	}
	if err := f.d.startupSafe(f.d.ctx, st, agents.Pi, f.pane.PID); !errors.Is(err, errRevokedBefore) {
		t.Fatalf("startup check after unpair = %v, want errRevokedBefore", err)
	}
}

func TestQueueTextAfterUnpairRefused(t *testing.T) {
	f, _ := round4Fixture(t)
	f.d.dirty = map[int64]bool{}
	f.d.actions = map[int64]inbound.Action{}
	f.d.nextPrep = map[int64]time.Time{}
	if !f.d.queueText(f.th.ID, 300, 0, "hello", "text", inbound.ActText) {
		t.Fatal("paired queueText refused (negative control)")
	}
	if _, err := Unpair(f.d.ctx, f.d.st); err != nil {
		t.Fatal(err)
	}
	if f.d.queueText(f.th.ID, 301, 0, "hello again", "text", inbound.ActText) {
		t.Fatal("queueText created a row after unpair")
	}
	if _, ok, err := f.d.st.InboundByID(f.d.ctx, -301); err != nil || ok {
		t.Fatalf("row -301 exists = %v, %v; want absent", ok, err)
	}
}

func TestOwnerCheckStoreErrorFailsClosed(t *testing.T) {
	f, _ := round4Fixture(t)
	if err := f.d.st.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.d.ownerCheck(f.d.ctx); !errors.Is(err, errRetryBefore) {
		t.Fatalf("ownerCheck with closed store = %v, want errRetryBefore", err)
	}
}

type launchRex struct {
	*targetRex
	launches int
}

func (r *launchRex) Whoami(context.Context) (rex.Whoami, error) {
	return rex.Whoami{InstanceID: "i1", HostID: "h1"}, nil
}
func (r *launchRex) Sessions(context.Context) ([]rex.Session, error) {
	return []rex.Session{{ID: "S1", Label: "rex-tg"}}, nil
}
func (r *launchRex) NewWindow(context.Context, string, rex.Tab) (rex.Started, error) {
	r.launches++
	return rex.Started{SessionID: "S1", WindowID: "W2", BlockID: "B9"}, nil
}
func (r *launchRex) NewSession(context.Context, string, rex.Tab) (rex.Started, error) {
	r.launches++
	return rex.Started{SessionID: "S2", WindowID: "W2", BlockID: "B9"}, nil
}

// A /new launch authorized before unpair must not open a tab after
// the unpair transaction commits.
func TestStartTabAfterUnpairLaunchesNothing(t *testing.T) {
	f, r := round4Fixture(t)
	lr := &launchRex{targetRex: r}
	f.d.rx = lr
	a := newAgent{key: "pi", rt: agents.Pi, command: []string{"pi"}}
	if _, _, err := f.d.startTab(a, t.TempDir()); err != nil {
		t.Fatalf("paired startTab = %v, want nil (negative control)", err)
	}
	if lr.launches != 1 {
		t.Fatalf("launches = %d, want 1", lr.launches)
	}
	if _, err := Unpair(f.d.ctx, f.d.st); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.d.startTab(a, t.TempDir()); !errors.Is(err, errRevokedBefore) {
		t.Fatalf("startTab after unpair = %v, want errRevokedBefore", err)
	}
	if lr.launches != 1 {
		t.Fatalf("launches after unpair = %d, want still 1", lr.launches)
	}
}

// A claimed Pi automation must not execute after unpair commits; the
// run is skipped, not left running.
func TestAutomationRunAfterUnpairDoesNotExecute(t *testing.T) {
	f, _ := round4Fixture(t)
	f.d.automationSlots = make(chan struct{}, 1)
	ran := make(chan struct{}, 1)
	f.d.automationRun = func(context.Context, string) (string, error) {
		ran <- struct{}{}
		return "done", nil
	}
	def := automation.Definition{ID: "a1", Owner: 1, Action: automation.Pi, Text: "hi"}
	run := automation.Run{ID: "r1", Automation: "a1", State: automation.Running}
	if _, err := Unpair(f.d.ctx, f.d.st); err != nil {
		t.Fatal(err)
	}
	f.d.startAutomationRun(def, run)
	f.d.wg.Wait()
	select {
	case <-ran:
		t.Fatal("automation executed after unpair")
	default:
	}
}

// Unpair landing during the Rex Process RPC inside startupSafe must
// still stop the key: the owner check runs after the RPC, not before.
func TestStartupSafeUnpairDuringProcessRPCRevoked(t *testing.T) {
	f, r := round4Fixture(t)
	f.d.rules = registry.Rules{PiArgv0: []string{"pi"}}
	r.process = func() {
		if _, err := Unpair(f.d.ctx, f.d.st); err != nil {
			t.Error(err)
		}
	}
	st := rex.Started{SessionID: f.pane.Session, BlockID: f.pane.Block}
	if err := f.d.startupSafe(f.d.ctx, st, agents.Pi, f.pane.PID); !errors.Is(err, errRevokedBefore) {
		t.Fatalf("startup check with unpair during RPC = %v, want errRevokedBefore", err)
	}
}

// A zero owner is nobody: the revocation check must not authorize it.
func TestOwnerCheckZeroOwnerRevoked(t *testing.T) {
	f, _ := round4Fixture(t)
	f.d.ownerUser, f.d.ownerChat = 0, 0
	if err := f.d.ownerCheck(f.d.ctx); !errors.Is(err, errRevokedBefore) {
		t.Fatalf("zero-owner check = %v, want errRevokedBefore", err)
	}
}

// /destroy waits on the topic lock (and then the sender queue) before
// DeleteForumTopic dispatches; unpair in that window must stop it.
// The owner check lives inside the sender closure for this reason.
func TestDestroyAfterUnpairDeletesNothing(t *testing.T) {
	f, _ := round4Fixture(t)
	d := f.d
	d.busy = map[int64]bool{}
	d.recreating = map[int64]bool{}
	d.delivering = map[int64]*delivery{}
	srv := tgtest.New(t)
	d.snd = sender.New(d.st, srv.Client(), sender.Options{Burst: 20})
	ctx, cancel := context.WithCancel(d.ctx)
	done := make(chan struct{})
	go func() { defer close(done); _ = d.snd.Run(ctx) }()
	defer func() { cancel(); <-done }()

	unlock := d.lockTopic(f.th.ID)
	d.destroyCommand(f.th, 900, "confirm")
	if _, err := Unpair(d.ctx, d.st); err != nil {
		t.Fatal(err)
	}
	unlock()
	d.wg.Wait()
	if calls := srv.Calls("deleteForumTopic"); len(calls) != 0 {
		t.Fatalf("deleteForumTopic calls after unpair = %d, want 0", len(calls))
	}
}

// Voice setup must not install software after unpair commits.
func TestSetupHexAfterUnpairInstallsNothing(t *testing.T) {
	f, _ := round4Fixture(t)
	d := f.d
	srv := tgtest.New(t)
	d.snd = sender.New(d.st, srv.Client(), sender.Options{Burst: 20})
	ctx, cancel := context.WithCancel(d.ctx)
	done := make(chan struct{})
	go func() { defer close(done); _ = d.snd.Run(ctx) }()
	defer func() { cancel(); <-done }()
	brew := filepath.Join(t.TempDir(), "brew")
	if err := os.WriteFile(brew, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	d.voiceLookPath = func(name string) (string, error) {
		if name == "brew" {
			return brew, nil
		}
		return "", errors.New("not found")
	}
	ran := 0
	d.voiceCommand = func(context.Context, string, ...string) ([]byte, error) {
		ran++
		return nil, nil
	}
	if _, err := Unpair(d.ctx, d.st); err != nil {
		t.Fatal(err)
	}
	d.setupHex(1, 5)
	if ran != 0 {
		t.Fatalf("voice setup ran %d commands after unpair, want 0", ran)
	}
}

// Each unpair bumps the epoch from the stored value inside its
// transaction, so a stalled unpair cannot regress it.
func TestUnpairEpochMonotonic(t *testing.T) {
	f, _ := round4Fixture(t)
	if err := f.d.st.Set(f.d.ctx, ownerEpochKV, "5"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"6", "7"} {
		if _, err := Unpair(f.d.ctx, f.d.st); err != nil {
			t.Fatal(err)
		}
		got, ok, err := f.d.st.Get(f.d.ctx, ownerEpochKV)
		if err != nil || !ok || got != want {
			t.Fatalf("epoch = %q, %v, %v; want %s", got, ok, err, want)
		}
	}
}

// A user rename authorized before unpair must not rename pane, tab, or
// topic after it commits.
func TestRunRenameAfterUnpairRenamesNothing(t *testing.T) {
	f, _ := round4Fixture(t)
	if _, err := Unpair(f.d.ctx, f.d.st); err != nil {
		t.Fatal(err)
	}
	rep := f.d.runRename(f.plan("X", false))
	if rep.topic || rep.pane || rep.tab || len(f.edit) != 0 || len(f.rx.panes) != 0 || len(f.rx.tabs) != 0 {
		t.Fatalf("rename after unpair: rep %+v edits %v panes %v tabs %v", rep, f.edit, f.rx.panes, f.rx.tabs)
	}
}

// Own-session rename: unpair landing during the topic edit must stop
// the syncTab tab rename that follows.
func TestRunRenameOwnSessionUnpairDuringEditRenamesNoTab(t *testing.T) {
	f := newRenameFixture(t, true, false)
	f.d.ownerUser, f.d.ownerChat = 1, 1
	if err := f.d.st.Set(f.d.ctx, ownerEpochKV, "0"); err != nil {
		t.Fatal(err)
	}
	f.d.editTopicFn = func(store.Thread, string) error {
		if _, err := Unpair(f.d.ctx, f.d.st); err != nil {
			t.Error(err)
		}
		return nil
	}
	rep := f.d.runRename(f.plan("X", false))
	if rep.tab || len(f.rx.tabs) != 0 {
		t.Fatalf("own-session rename after unpair during edit: rep %+v tabs %v", rep, f.rx.tabs)
	}
}
