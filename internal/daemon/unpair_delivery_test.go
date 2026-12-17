package daemon

import (
	"context"
	"fmt"
	"testing"
	"time"

	"rex-tg/internal/agents"
	"rex-tg/internal/inbound"
	"rex-tg/internal/sender"
	"rex-tg/internal/store"
)

// deliveryDaemon is a storeDaemon with the core-loop maps pump,
// onPrepared, and tickSchedules touch, plus one live topic.
func deliveryDaemon(t *testing.T) (*daemon, store.Thread, time.Time) {
	t.Helper()
	d := storeDaemon(t)
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	d.now = func() time.Time { return now }
	d.snd = sender.New(d.st, nil, sender.Options{})
	d.joining = map[int64]int64{}
	d.extra = map[int64][]int64{}
	d.actions = map[int64]inbound.Action{}
	d.dirty = map[int64]bool{}
	d.busy = map[int64]bool{}
	d.nextPrep = map[int64]time.Time{}
	d.ctlPending = map[int64]ctlSet{}
	d.sched = map[int64]schedule{}
	conv, err := d.st.UpsertConversation(d.ctx, store.Conversation{Runtime: agents.Pi, NativeID: "c1", FirstSeenAt: now})
	if err != nil {
		t.Fatal(err)
	}
	th, err := d.st.LinkTopic(d.ctx, 7, 11, conv.ID, "topic", now)
	if err != nil {
		t.Fatal(err)
	}
	return d, th, now
}

func queueFrom(t *testing.T, d *daemon, th store.Thread, updateID, fromID int64, now time.Time) {
	t.Helper()
	_, err := d.st.InsertInbound(d.ctx, store.Inbound{
		UpdateID: updateID, ChatID: th.ChatID, MessageThreadID: th.MessageThreadID,
		FromID: fromID, Kind: "text", Body: "do the thing", ThreadID: th.ID,
		State: store.InboundQueued, CreatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	d.dirty[th.ID] = true
}

func inboundState(t *testing.T, d *daemon, updateID int64) string {
	t.Helper()
	in, ok, err := d.st.InboundByID(context.Background(), updateID)
	if err != nil || !ok {
		t.Fatalf("InboundByID(%d) = %v, %v", updateID, ok, err)
	}
	return in.State
}

// Input queued by an owner who has since been unpaired must not type into
// a pane after the restart: pump delivers nothing while no owner is
// paired, and refuses the old owner's rows once a different owner pairs.
func TestPumpRefusesUnpairedAndOldOwnerInput(t *testing.T) {
	d, th, now := deliveryDaemon(t)
	queueFrom(t, d, th, 100, 7, now)

	d.ownerUser = 0 // unpaired, daemon restarted
	d.pump(now)
	if got := inboundState(t, d, 100); got != store.InboundQueued {
		t.Errorf("while unpaired: state %q, want still queued (not delivered, not refused)", got)
	}
	if d.busy[th.ID] {
		t.Error("while unpaired: delivery started")
	}

	d.ownerUser = 8 // a different account paired
	d.pump(now)
	if got := inboundState(t, d, 100); got != store.InboundRefused {
		t.Errorf("old owner's row after a new owner paired: state %q, want refused", got)
	}
	if d.busy[th.ID] {
		t.Error("old owner's row started delivery")
	}
}

// The last check before typing re-verifies the sender, so a row prepared
// for the old owner is refused rather than typed.
func TestOnPreparedRefusesOldOwnerInput(t *testing.T) {
	d, th, now := deliveryDaemon(t)
	queueFrom(t, d, th, 101, 7, now)
	d.ownerUser = 8
	d.busy[th.ID] = true
	in, _, err := d.st.InboundByID(d.ctx, 101)
	if err != nil {
		t.Fatal(err)
	}
	d.onPrepared(evPrepared{thread: th.ID, in: in, res: prepResult{kind: prepGo, conv: th.CurrentConversationID}})
	if got := inboundState(t, d, 101); got != store.InboundRefused {
		t.Errorf("state %q, want refused", got)
	}
	if d.busy[th.ID] {
		t.Error("thread still busy after refusal")
	}
}

// A legacy /at schedule must not fire while no owner is paired.
func TestTickSchedulesRequiresPairedOwner(t *testing.T) {
	d, th, now := deliveryDaemon(t)
	record := fmt.Sprintf(`{"thread":%d,"at":%d,"text":"queued by the old owner","created":%d}`,
		th.ID, now.Add(-time.Minute).Unix(), now.Add(-time.Hour).Unix())
	if err := d.st.Set(d.ctx, schedKey(5), record); err != nil {
		t.Fatal(err)
	}
	d.ownerUser = 0
	d.tickSchedules(now)
	qs, err := d.st.QueuedInbound(d.ctx, th.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(qs) != 0 {
		t.Errorf("schedule queued %d rows while unpaired, want none", len(qs))
	}
}

// The common recovery is unpair, secure the Telegram account, then pair
// the same account again. Input queued before unpair -- possibly by
// whoever had the account -- must not type then either: unpair ends the
// queued rows itself, in its transaction.
func TestUnpairEndsQueuedInputForSameAccountRepair(t *testing.T) {
	d, th, now := deliveryDaemon(t)
	queueFrom(t, d, th, 110, 7, now)
	// A row already delivered is history and stays as it is.
	if _, err := d.st.InsertInbound(d.ctx, store.Inbound{
		UpdateID: 111, ChatID: th.ChatID, MessageThreadID: th.MessageThreadID,
		FromID: 7, Kind: "text", Body: "already typed", ThreadID: th.ID,
		State: store.InboundDelivered, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.st.Set(d.ctx, "owner_user_id", "7"); err != nil {
		t.Fatal(err)
	}
	if err := d.st.Set(d.ctx, "owner_chat_id", "7"); err != nil {
		t.Fatal(err)
	}
	was, err := Unpair(d.ctx, d.st)
	if err != nil || !was {
		t.Fatalf("Unpair = %v, %v, want true, nil", was, err)
	}
	in, ok, err := d.st.InboundByID(d.ctx, 110)
	if err != nil || !ok {
		t.Fatalf("InboundByID(110) = %v, %v", ok, err)
	}
	if in.State != store.InboundRefused || in.Reason != "unpaired" {
		t.Errorf("queued row after unpair: state %q reason %q, want refused/unpaired", in.State, in.Reason)
	}
	if got := inboundState(t, d, 111); got != store.InboundDelivered {
		t.Errorf("delivered row after unpair: state %q, want delivered", got)
	}
	// The same account pairs again; the old row still does not type.
	d.ownerUser = 7
	d.dirty[th.ID] = true
	d.pump(now)
	if got := inboundState(t, d, 110); got != store.InboundRefused {
		t.Errorf("after same-account re-pair: state %q, want refused", got)
	}
	if d.busy[th.ID] {
		t.Error("pre-unpair row started delivery after same-account re-pair")
	}
}

// After unpair and a new pairing, the old owner's topics are still open.
// A /rekey by the new owner must not post the keyboard note -- whose
// buttons carry the new key -- into the old chat, and a part queued for
// an old topic must be sent without buttons.
func TestRekeyKeyboardNoteSkipsOldOwnerChat(t *testing.T) {
	d, oldTh, now := deliveryDaemon(t) // topic in chat 7, the old owner
	conv, err := d.st.UpsertConversation(d.ctx, store.Conversation{Runtime: agents.Pi, NativeID: "c2", FirstSeenAt: now})
	if err != nil {
		t.Fatal(err)
	}
	newTh, err := d.st.LinkTopic(d.ctx, 8, 12, conv.ID, "topic", now)
	if err != nil {
		t.Fatal(err)
	}
	// A new account (8) has paired after the unpair.
	d.ownerUser, d.ownerChat = 8, 8
	d.kb.ownerChat.Store(8)
	if !d.rekey(d.ctx) {
		t.Fatal("rekey failed")
	}
	key := "keyboard:" + d.kb.value()
	if _, ok, err := d.st.OutboxIDByKey(d.ctx, oldTh.ID, key); err != nil || ok {
		t.Errorf("keyboard note queued for the old owner's topic: ok %v, err %v, want none", ok, err)
	}
	if _, ok, err := d.st.OutboxIDByKey(d.ctx, newTh.ID, key); err != nil || !ok {
		t.Errorf("keyboard note for the new owner's topic: ok %v, err %v, want queued", ok, err)
	}
	// A part for an old topic carries no keyboard; the new owner's does.
	if kb := d.kb.forPart(store.Part{Kind: "notice", Key: key, ThreadID: oldTh.ID, ChatID: 7}); kb != nil {
		t.Error("part for the old owner's chat carries a keyboard")
	}
	if kb := d.kb.forPart(store.Part{Kind: "notice", Key: key, ThreadID: newTh.ID, ChatID: 8}); kb == nil {
		t.Error("part for the new owner's chat has no keyboard")
	}
	// While nobody is paired, no part carries the key.
	d.kb.ownerChat.Store(0)
	if kb := d.kb.forPart(store.Part{Kind: "notice", Key: key, ThreadID: newTh.ID, ChatID: 8}); kb != nil {
		t.Error("part carries a keyboard while nobody is paired")
	}
}
