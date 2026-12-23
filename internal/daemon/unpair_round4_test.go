package daemon

import (
	"context"
	"errors"
	"testing"
	"time"

	"rex-tg/internal/agents"
	"rex-tg/internal/inbound"
	"rex-tg/internal/registry"
	"rex-tg/internal/rex"
	"rex-tg/internal/sender"
	"rex-tg/internal/store"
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
	for k, v := range map[string]string{"owner_user_id": "1", "owner_chat_id": "1"} {
		if err := f.d.st.Set(f.d.ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.d.st.InsertInbound(f.d.ctx, store.Inbound{
		UpdateID: 200, ChatID: f.th.ChatID, MessageThreadID: f.th.MessageThreadID,
		FromID: 1, TGMessageID: 42, Kind: "text", Body: "do the thing", ThreadID: f.th.ID,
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
	started, done := make(chan struct{}), make(chan error, 1)
	go func() {
		close(started)
		done <- f.d.typeInto(f.d.ctx, f.th.ID, 200, f.pane, "do the thing", 0, "enter", false, false, false, false)
	}()
	<-started // the lock was held before the worker spawned, so it is now blocked in beginPaneInput (or about to be) and cannot dispatch before the unlock below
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
	if err := f.d.typeInto(f.d.ctx, f.th.ID, 200, f.pane, "do the thing", 0, "enter", false, false, false, false); err != nil {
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
	if err := f.d.typeInto(f.d.ctx, f.th.ID, 200, f.pane, "do the thing", 0, "enter", false, false, false, false); !errors.Is(err, errRevokedAfter) {
		t.Fatalf("typeInto = %v, want errRevokedAfter", err)
	}
	if r.pastes != 1 || r.keys != 0 {
		t.Fatalf("pastes %d, keys %d; want 1, 0", r.pastes, r.keys)
	}
}

// The revoked outcome must not be rewritten by the completion handler:
// no requeue, no unknown, the row stays refused/unpaired. A control row
// revoked while typing also drops its pending value (memory and store)
// and its joined extras, as the other terminal outcomes do.
func TestOnTypedRevokedLeavesRowRefused(t *testing.T) {
	f, _ := round4Fixture(t)
	f.d.ctlPending = map[int64]ctlSet{}
	if !f.d.keepPending(200, ctlSet{conv: f.conv.ID, name: "model", value: "x"}) {
		t.Fatal("keepPending failed")
	}
	f.d.extra = map[int64][]int64{200: {99}}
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
	if _, ok := f.d.ctlPending[200]; ok {
		t.Fatal("ctlPending still holds the revoked row")
	}
	if _, ok, err := f.d.st.Get(f.d.ctx, ctlPendingKey(200)); err != nil || ok {
		t.Fatalf("stored ctl_pending = %v, %v; want gone", ok, err)
	}
	if _, ok := f.d.extra[200]; ok {
		t.Fatal("extra still holds the revoked row")
	}
}

// startTyping must wire the row ID into the worker: the same hold-lock
// interleaving through startTyping (not typeInto directly) dispatches
// nothing after unpair. Passing 0 instead would paste and submit here.
func TestStartTypingWiresRowIDIntoWorker(t *testing.T) {
	f, r := round4Fixture(t)
	// startTyping owns the queued -> typing transition, so rewind the row.
	if err := f.d.st.SetInboundState(f.d.ctx, 200, store.InboundQueued, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	f.d.delivering = map[int64]*delivery{}
	in, ok, err := f.d.st.InboundByID(f.d.ctx, 200)
	if err != nil || !ok {
		t.Fatalf("row = %+v, %v, %v", in, ok, err)
	}
	unlock := f.d.lockPaneInput(f.pane.Session, f.pane.Block)
	f.d.startTyping(f.th, in, prepResult{pane: f.pane, rt: agents.Codex})
	// The lock was held before the worker spawned, so it cannot pass
	// beginPaneInput before the unlock below; unpair lands while it waits.
	if _, err := Unpair(f.d.ctx, f.d.st); err != nil {
		t.Fatal(err)
	}
	unlock()
	select {
	case ev := <-f.d.events:
		typed, ok := ev.(evTyped)
		if !ok || !errors.Is(typed.err, errRevokedBefore) {
			t.Fatalf("event = %#v, want evTyped errRevokedBefore", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no evTyped from the startTyping worker")
	}
	if r.pastes != 0 || r.keys != 0 {
		t.Fatalf("pastes %d, keys %d; want 0, 0", r.pastes, r.keys)
	}
	got, ok, err := f.d.st.InboundByID(f.d.ctx, 200)
	if err != nil || !ok || got.State != store.InboundRefused {
		t.Fatalf("row = %+v, %v, %v; want refused", got, ok, err)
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

// Completion handling must not let a non-revoked outcome mask unpair:
// deliveryCheck reports pause/process/topic before the row, and a prompt
// after the paste or a failed paste returns without reading it, so
// onTyped can receive these errors for a row unpair already refused.
// The row stays refused/unpaired and no reaction or notice is queued.
func TestOnTypedAfterUnpairWithOtherErrorsLeavesRowRefused(t *testing.T) {
	for _, outcome := range []error{errTargetBefore, errGoneBefore, errStoppedAfter, errPaste, errSubmit, nil} {
		name := "success"
		if outcome != nil {
			name = outcome.Error()
		}
		t.Run(name, func(t *testing.T) {
			f, _ := round4Fixture(t)
			f.d.snd = sender.New(f.d.st, nil, sender.Options{})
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
			f.d.onTyped(evTyped{thread: f.th.ID, in: in, err: outcome})
			got, _, err := f.d.st.InboundByID(f.d.ctx, 200)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != store.InboundRefused || got.Reason != "unpaired" {
				t.Fatalf("row = %q/%q, want refused/unpaired", got.State, got.Reason)
			}
			if pending, err := f.d.st.PendingReactions(f.d.ctx, time.Now().Add(-time.Hour)); err != nil || len(pending) != 0 {
				t.Fatalf("pending reactions = %+v, %v; want none", pending, err)
			}
			for _, key := range []string{"reply:refused:200", "typing-unknown:200"} {
				if _, ok, err := f.d.st.OutboxIDByKey(f.d.ctx, f.th.ID, key); err != nil || ok {
					t.Fatalf("outbox %q = %v, %v; want none queued", key, ok, err)
				}
			}
		})
	}
}

// Unpair landing while the vim settle reads the screen must stop the
// settle key: the check before SendKeys re-reads the row.
func TestUnpairDuringVimSettlePressesNoKey(t *testing.T) {
	f, r := round4Fixture(t)
	r.screen = piVim("NORMAL")
	r.capture = func() {
		if _, err := Unpair(f.d.ctx, f.d.st); err != nil {
			t.Error(err)
		}
	}
	if err := f.d.typeInto(f.d.ctx, f.th.ID, 200, f.pane, "do the thing", 0, "enter", true, false, false, false); !errors.Is(err, errRevokedBefore) {
		t.Fatalf("typeInto = %v, want errRevokedBefore", err)
	}
	if r.pastes != 0 || r.keys != 0 {
		t.Fatalf("pastes %d, keys %d; want 0, 0", r.pastes, r.keys)
	}
}

// Unpair landing while the guard reads the screen must stop the paste:
// the recheck after the guard read re-reads the row.
func TestUnpairDuringGuardCheckDispatchesNothing(t *testing.T) {
	f, r := round4Fixture(t)
	r.capture = func() {
		if _, err := Unpair(f.d.ctx, f.d.st); err != nil {
			t.Error(err)
		}
	}
	if err := f.d.typeInto(f.d.ctx, f.th.ID, 200, f.pane, "do the thing", 0, "enter", false, false, true, false); !errors.Is(err, errRevokedBefore) {
		t.Fatalf("typeInto = %v, want errRevokedBefore", err)
	}
	if r.pastes != 0 || r.keys != 0 {
		t.Fatalf("pastes %d, keys %d; want 0, 0", r.pastes, r.keys)
	}
}

// statusRex answers the error-recovery status check, optionally running a
// hook (unpair) while that RPC is in flight.
type statusRex struct {
	*targetRex
	onStatus func()
	calls    int
	// fireOn is the ProgramStatus call (1-based) that runs onStatus;
	// 0 means the first.
	fireOn int
}

func (r *statusRex) ProgramStatus(context.Context, string, string) ([]rex.StatusRecord, error) {
	r.calls++
	if r.onStatus != nil && (r.fireOn == 0 || r.calls == r.fireOn) {
		fn := r.onStatus
		r.onStatus = nil
		fn()
	}
	return []rex.StatusRecord{{State: "error", UpdatedAt: time.Now(),
		Owner: &rex.ProcOwner{PID: r.pane.PID, Name: r.pane.ProcessName}}}, nil
}

// Unpair landing while the error-recovery status RPC is in flight must
// stop the paste: the row is re-read after that RPC, before dispatch.
func TestUnpairDuringErrorRecoveryCheckDispatchesNothing(t *testing.T) {
	f, r := round4Fixture(t)
	if err := f.d.st.SetPaneState(f.d.ctx, f.pane.ID, "error", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	sr := &statusRex{targetRex: r, onStatus: func() {
		if _, err := Unpair(f.d.ctx, f.d.st); err != nil {
			t.Error(err)
		}
	}}
	f.d.rx = sr
	if err := f.d.typeInto(f.d.ctx, f.th.ID, 200, f.pane, "do the thing", 0, "enter", false, false, false, true); !errors.Is(err, errRevokedBefore) {
		t.Fatalf("typeInto = %v, want errRevokedBefore", err)
	}
	if r.pastes != 0 || r.keys != 0 {
		t.Fatalf("pastes %d, keys %d; want 0, 0", r.pastes, r.keys)
	}
}

// Same window on the Enter side, on the real prepare combination
// (guard and errorRecovery together): unpair during the second status
// RPC, after the paste, must stop Enter.
func TestUnpairDuringErrorRecoverySubmitCheckStopsEnter(t *testing.T) {
	f, r := round4Fixture(t)
	if err := f.d.st.SetPaneState(f.d.ctx, f.pane.ID, "error", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	sr := &statusRex{targetRex: r, fireOn: 2, onStatus: func() {
		if _, err := Unpair(f.d.ctx, f.d.st); err != nil {
			t.Error(err)
		}
	}}
	f.d.rx = sr
	if err := f.d.typeInto(f.d.ctx, f.th.ID, 200, f.pane, "do the thing", 0, "enter", false, false, true, true); !errors.Is(err, errRevokedAfter) {
		t.Fatalf("typeInto = %v, want errRevokedAfter", err)
	}
	if r.pastes != 1 || r.keys != 0 {
		t.Fatalf("pastes %d, keys %d; want 1, 0", r.pastes, r.keys)
	}
}
