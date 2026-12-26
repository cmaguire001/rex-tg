package daemon

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"rex-tg/internal/agents"
	"rex-tg/internal/config"
	"rex-tg/internal/inbound"
	"rex-tg/internal/registry"
	"rex-tg/internal/rex"
	"rex-tg/internal/sender"
	"rex-tg/internal/store"

	"modernc.org/sqlite"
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

// orderRex logs the Rex calls typeInto makes, in order, so a test can pin
// that no Rex call runs between the error-recovery status check and the
// paste or Enter it guards.
type orderRex struct {
	*statusRex
	order []string
}

func (r *orderRex) Process(ctx context.Context, session, block string) (rex.Process, error) {
	r.order = append(r.order, "process")
	return r.targetRex.Process(ctx, session, block)
}

func (r *orderRex) ProgramStatus(ctx context.Context, session, block string) ([]rex.StatusRecord, error) {
	r.order = append(r.order, "status")
	return r.statusRex.ProgramStatus(ctx, session, block)
}

func (r *orderRex) Capture(ctx context.Context, session, block string) (string, error) {
	r.order = append(r.order, "capture")
	return r.targetRex.Capture(ctx, session, block)
}

func (r *orderRex) Paste(ctx context.Context, session, block, text string) error {
	r.order = append(r.order, "paste")
	return r.targetRex.Paste(ctx, session, block, text)
}

func (r *orderRex) SendKeys(ctx context.Context, session, block string, keys ...string) error {
	r.order = append(r.order, "keys")
	return r.targetRex.SendKeys(ctx, session, block, keys...)
}

// The recheck after the error-recovery status check must be local only:
// a Rex Process call there would age the status by one RPC, so an agent
// resuming or showing a prompt during it would be missed. Pin the call
// order: status immediately before paste, status immediately before Enter.
func TestErrorRecoveryRecheckMakesNoRexCallAfterStatus(t *testing.T) {
	f, r := round4Fixture(t)
	if err := f.d.st.SetPaneState(f.d.ctx, f.pane.ID, "error", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	or := &orderRex{statusRex: &statusRex{targetRex: r}}
	f.d.rx = or
	if err := f.d.typeInto(f.d.ctx, f.th.ID, 200, f.pane, "do the thing", 0, "enter", false, false, true, true); err != nil {
		t.Fatal(err)
	}
	want := []string{"process", "capture", "process", "status", "paste",
		"process", "capture", "process", "status", "keys"}
	if len(or.order) != len(want) {
		t.Fatalf("Rex call order = %v; want %v", or.order, want)
	}
	for i := range want {
		if or.order[i] != want[i] {
			t.Fatalf("Rex call order = %v; want %v", or.order, want)
		}
	}
	if r.pastes != 1 || r.keys != 1 {
		t.Fatalf("pastes %d, keys %d; want 1, 1", r.pastes, r.keys)
	}
}

// A /pause landing while the error-recovery status RPC is in flight must
// stop the paste, and on the Enter side must stop Enter: pause is a local
// atomic, so the post-status recheck can still see it without a Rex call.
func TestPauseDuringErrorRecoveryCheckStopsDispatch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fireOn int
		want   error
		pastes int
	}{
		{"paste", 1, errPausedBefore, 0},
		{"enter", 2, errStoppedAfter, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := round4Fixture(t)
			if err := f.d.st.SetPaneState(f.d.ctx, f.pane.ID, "error", "", time.Now()); err != nil {
				t.Fatal(err)
			}
			sr := &statusRex{targetRex: r, fireOn: tc.fireOn, onStatus: func() {
				f.d.paused.Store(true)
			}}
			f.d.rx = sr
			if err := f.d.typeInto(f.d.ctx, f.th.ID, 200, f.pane, "do the thing", 0, "enter", false, false, true, true); !errors.Is(err, tc.want) {
				t.Fatalf("typeInto = %v, want %v", err, tc.want)
			}
			if r.pastes != tc.pastes || r.keys != 0 {
				t.Fatalf("pastes %d, keys %d; want %d, 0", r.pastes, r.keys, tc.pastes)
			}
		})
	}
}

// A binding change (topic closed, /clear takeover) landing while the
// error-recovery status RPC is in flight must stop the paste, and on the
// Enter side must stop Enter: the binding is store state, so the
// post-status recheck can still see it locally.
func TestBindingChangeDuringErrorRecoveryCheckStopsDispatch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fireOn int
		want   error
		pastes int
	}{
		{"paste", 1, errTargetBefore, 0},
		{"enter", 2, errStoppedAfter, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := round4Fixture(t)
			if err := f.d.st.SetPaneState(f.d.ctx, f.pane.ID, "error", "", time.Now()); err != nil {
				t.Fatal(err)
			}
			sr := &statusRex{targetRex: r, fireOn: tc.fireOn, onStatus: func() {
				if err := f.d.st.SetThreadStatus(f.d.ctx, f.th.ID, store.ThreadClosed); err != nil {
					t.Error(err)
				}
			}}
			f.d.rx = sr
			if err := f.d.typeInto(f.d.ctx, f.th.ID, 200, f.pane, "do the thing", 0, "enter", false, false, true, true); !errors.Is(err, tc.want) {
				t.Fatalf("typeInto = %v, want %v", err, tc.want)
			}
			if r.pastes != tc.pastes || r.keys != 0 {
				t.Fatalf("pastes %d, keys %d; want %d, 0", r.pastes, r.keys, tc.pastes)
			}
		})
	}
}

// round4FixtureAt is round4Fixture with a known database path, so tests can
// fault-inject through a second SQLite connection (table renames, exclusive
// locks) without touching the shared rename fixture.
func round4FixtureAt(t *testing.T) (*renameFixture, *targetRex, string) {
	t.Helper()
	return round4FixtureAtPath(t, filepath.Join(t.TempDir(), "db"))
}

func round4FixtureAtPath(t *testing.T, path string) (*renameFixture, *targetRex, string) {
	t.Helper()
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	conv, err := st.UpsertConversation(ctx, store.Conversation{Runtime: agents.Pi, NativeID: "mine", Transcript: "/x/mine", CWD: "/work/app", Title: "Fix login", FirstSeenAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	pane, err := st.UpsertPane(ctx, "local", "B2", "S1", "pane one", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetPaneOccupant(ctx, pane.ID, conv.ID, 1, "node", "hook"); err != nil {
		t.Fatal(err)
	}
	pane, _ = st.Pane(ctx, pane.ID)
	th, err := st.LinkTopic(ctx, 1, 5, conv.ID, "name", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	d := &daemon{st: st, ctx: ctx, cfg: config.Default(t.TempDir()), now: time.Now,
		events: make(chan any, 16), regq: newJobQueue(),
		log: slog.New(slog.NewTextHandler(io.Discard, nil)), timing: Timing{}.withDefaults()}
	r := &targetRex{pane: pane}
	d.rx = r
	d.reg = registry.New(st, nil, registry.Options{})
	d.ownerUser, d.ownerChat = 1, 1
	for k, v := range map[string]string{"owner_user_id": "1", "owner_chat_id": "1"} {
		if err := st.Set(ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.InsertInbound(ctx, store.Inbound{
		UpdateID: 200, ChatID: th.ChatID, MessageThreadID: th.MessageThreadID,
		FromID: 1, TGMessageID: 42, Kind: "text", Body: "do the thing", ThreadID: th.ID,
		State: store.InboundQueued, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	started, err := st.SetInboundStateIf(ctx, 200, store.InboundTyping, "", time.Now(), store.InboundQueued)
	if err != nil || !started {
		t.Fatalf("typing transition = %v, %v", started, err)
	}
	if err := st.SetPaneState(ctx, pane.ID, "error", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	return &renameFixture{d: d, pane: pane, conv: conv, th: th}, r, path
}

// renameStoreTable hides a store table through a second connection, so the
// next read of it fails. legacy_alter_table keeps foreign-key references
// pointing at the old name, which is what makes the read fail.
func renameStoreTable(t *testing.T, path, table string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		"PRAGMA legacy_alter_table=ON",
		"PRAGMA foreign_keys=OFF",
		"ALTER TABLE " + table + " RENAME TO " + table + "_hidden",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// An actual pane binding change (a different conversation/PID occupying the
// pane) landing while the status RPC is in flight must stop paste and
// Enter. This is the pane half of bindingStillCurrent, distinct from the
// thread-closed case above.
func TestPaneBindingChangeDuringErrorRecoveryCheckStopsDispatch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fireOn int
		want   error
		pastes int
	}{
		{"paste", 1, errTargetBefore, 0},
		{"enter", 2, errStoppedAfter, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := round4Fixture(t)
			if err := f.d.st.SetPaneState(f.d.ctx, f.pane.ID, "error", "", time.Now()); err != nil {
				t.Fatal(err)
			}
			other, err := f.d.st.UpsertConversation(f.d.ctx, store.Conversation{Runtime: agents.Pi, NativeID: "other", Transcript: "/x/other", FirstSeenAt: time.Now()})
			if err != nil {
				t.Fatal(err)
			}
			sr := &statusRex{targetRex: r, fireOn: tc.fireOn, onStatus: func() {
				if err := f.d.st.SetPaneOccupant(f.d.ctx, f.pane.ID, other.ID, 2, "node", "hook"); err != nil {
					t.Error(err)
				}
			}}
			f.d.rx = sr
			if err := f.d.typeInto(f.d.ctx, f.th.ID, 200, f.pane, "do the thing", 0, "enter", false, false, true, true); !errors.Is(err, tc.want) {
				t.Fatalf("typeInto = %v, want %v", err, tc.want)
			}
			if r.pastes != tc.pastes || r.keys != 0 {
				t.Fatalf("pastes %d, keys %d; want %d, 0", r.pastes, r.keys, tc.pastes)
			}
		})
	}
}

// Pause landing while the local store reads are in flight must still stop
// dispatch: the pause atomic is re-read after the binding and row reads,
// closest to Paste/Enter. A SQLite authorizer on the fixture connection
// sets paused while the inbound row read is being prepared -- after the
// binding reads, before the final pause recheck -- so only that final
// recheck can catch it. The authorizer is installed only on connections
// to this fixture's database file and armed inside the status hook, so
// earlier deliveryCheck reads do not trigger it.
func TestPauseDuringLocalRecheckReadsStopsDispatch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fireOn int
		want   error
		pastes int
	}{
		{"paste", 1, errPausedBefore, 0},
		{"enter", 2, errStoppedAfter, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var armed atomic.Bool
			var pause func()
			path := filepath.Join(t.TempDir(), "db")
			sqlite.RegisterConnectionHook(func(driverConn sqlite.ExecQuerierContext, dsn string) error {
				if !strings.Contains(dsn, path) {
					return nil
				}
				registerer, ok := driverConn.(sqlite.AuthorizerRegisterer)
				if !ok {
					return errors.New("driver does not support an authorizer")
				}
				return registerer.RegisterAuthorizer(func(action sqlite.AuthorizerActionCode, arg1, arg2, databaseName, triggerOrView string) sqlite.AuthorizerReturnCode {
					if armed.Load() && action == sqlite.AuthRead && arg1 == "inbound" {
						armed.Store(false)
						pause()
					}
					return sqlite.AuthorizerOK
				})
			})
			f, r, _ := round4FixtureAtPath(t, path)
			pause = func() { f.d.paused.Store(true) }
			sr := &statusRex{targetRex: r, fireOn: tc.fireOn, onStatus: func() { armed.Store(true) }}
			f.d.rx = sr
			if err := f.d.typeInto(f.d.ctx, f.th.ID, 200, f.pane, "do the thing", 0, "enter", false, false, true, true); !errors.Is(err, tc.want) {
				t.Fatalf("typeInto = %v, want %v", err, tc.want)
			}
			if r.pastes != tc.pastes || r.keys != 0 {
				t.Fatalf("pastes %d, keys %d; want %d, 0", r.pastes, r.keys, tc.pastes)
			}
		})
	}
}

// Each local read in the post-status recheck fails closed on its own:
// Thread, Pane, and InboundByID errors all return errRetryBefore from
// recheckLocalAfterStatus, with no dispatch path opening.
func TestRecheckLocalAfterStatusReadErrorsFailClosed(t *testing.T) {
	for _, table := range []string{"thread", "pane", "inbound"} {
		t.Run(table, func(t *testing.T) {
			f, _, path := round4FixtureAt(t)
			renameStoreTable(t, path, table)
			if err := f.d.recheckLocalAfterStatus(f.d.ctx, f.th.ID, 200, f.pane); !errors.Is(err, errRetryBefore) {
				t.Fatalf("recheckLocalAfterStatus with %s hidden = %v, want errRetryBefore", table, err)
			}
		})
	}
}

// The same read failures at typeInto level: a Thread or Inbound read error
// landing during the status RPC stops the paste (errRetryBefore) and, for
// Inbound, Enter (errStoppedAfter). A Pane read error is caught even
// earlier, by registry Ready inside errorRecoveryStillSafe; it is included
// to pin that no paste dispatches either way.
func TestReadErrorDuringErrorRecoveryCheckStopsDispatch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		table  string
		fireOn int
		want   error
		pastes int
	}{
		{"thread/paste", "thread", 1, errRetryBefore, 0},
		{"pane/paste", "pane", 1, errRetryBefore, 0},
		{"inbound/paste", "inbound", 1, errRetryBefore, 0},
		{"inbound/enter", "inbound", 2, errStoppedAfter, 1},
		{"thread/enter", "thread", 2, errStoppedAfter, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r, path := round4FixtureAt(t)
			sr := &statusRex{targetRex: r, fireOn: tc.fireOn, onStatus: func() {
				renameStoreTable(t, path, tc.table)
			}}
			f.d.rx = sr
			if err := f.d.typeInto(f.d.ctx, f.th.ID, 200, f.pane, "do the thing", 0, "enter", false, false, true, true); !errors.Is(err, tc.want) {
				t.Fatalf("typeInto = %v, want %v", err, tc.want)
			}
			if r.pastes != tc.pastes || r.keys != 0 {
				t.Fatalf("pastes %d, keys %d; want %d, 0", r.pastes, r.keys, tc.pastes)
			}
		})
	}
}

// Cancellation landing during the status RPC stops paste and Enter, and a
// cancelled context fails the local recheck directly.
func TestCancelDuringErrorRecoveryCheckStopsDispatch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fireOn int
		want   error
		pastes int
	}{
		{"paste", 1, errRetryBefore, 0},
		{"enter", 2, errStoppedAfter, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := round4Fixture(t)
			if err := f.d.st.SetPaneState(f.d.ctx, f.pane.ID, "error", "", time.Now()); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(f.d.ctx)
			defer cancel()
			sr := &statusRex{targetRex: r, fireOn: tc.fireOn, onStatus: cancel}
			f.d.rx = sr
			if err := f.d.typeInto(ctx, f.th.ID, 200, f.pane, "do the thing", 0, "enter", false, false, true, true); !errors.Is(err, tc.want) {
				t.Fatalf("typeInto = %v, want %v", err, tc.want)
			}
			if r.pastes != tc.pastes || r.keys != 0 {
				t.Fatalf("pastes %d, keys %d; want %d, 0", r.pastes, r.keys, tc.pastes)
			}
		})
	}
	t.Run("recheck", func(t *testing.T) {
		f, _ := round4Fixture(t)
		ctx, cancel := context.WithCancel(f.d.ctx)
		cancel()
		if err := f.d.recheckLocalAfterStatus(ctx, f.th.ID, 200, f.pane); !errors.Is(err, errTargetBefore) {
			t.Fatalf("recheckLocalAfterStatus cancelled = %v, want errTargetBefore", err)
		}
	})
}
