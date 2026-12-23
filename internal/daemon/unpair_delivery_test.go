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
	"rex-tg/internal/telegram"
)

// deliveryDaemon is a storeDaemon with the core-loop maps pump,
// onPrepared, and tickSchedules touch, plus one live topic.
func deliveryDaemon(t *testing.T) (*daemon, store.Thread, time.Time) {
	t.Helper()
	d := storeDaemon(t)
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	d.now = func() time.Time { return now }
	if err := d.st.Set(d.ctx, ownerEpochKV, "0"); err != nil {
		t.Fatal(err)
	}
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

// A row that is typing when unpair runs is live old-owner input too: if
// typing then fails before anything is pasted, the retry path writes it
// back to queued. Unpair must end typing rows in the same transaction,
// so no retry after revocation can make the row eligible again, not
// even when the same account pairs again after being secured.
func TestUnpairEndsTypingInputForSameAccountRepair(t *testing.T) {
	d, th, now := deliveryDaemon(t)
	queueFrom(t, d, th, 120, 7, now)
	if err := d.st.SetInboundState(d.ctx, 120, store.InboundTyping, "", now); err != nil {
		t.Fatal(err)
	}
	if err := d.st.Set(d.ctx, "owner_user_id", "7"); err != nil {
		t.Fatal(err)
	}
	if err := d.st.Set(d.ctx, "owner_chat_id", "7"); err != nil {
		t.Fatal(err)
	}
	if _, err := Unpair(d.ctx, d.st); err != nil {
		t.Fatal(err)
	}
	if got := inboundState(t, d, 120); got != store.InboundRefused {
		t.Errorf("typing row after unpair: state %q, want refused", got)
	}
	// The same account pairs again; nothing is queued or delivered.
	d.ownerUser = 7
	d.dirty[th.ID] = true
	d.pump(now)
	if got := inboundState(t, d, 120); got != store.InboundRefused {
		t.Errorf("after same-account re-pair: state %q, want refused", got)
	}
	if d.busy[th.ID] {
		t.Error("pre-unpair typing row started delivery after same-account re-pair")
	}
}

// Buffered messages join into one prompt when the joiner flushes. If
// unpair refused the parts before that flush, the flush must not create
// a fresh queued combined row.
func TestJoinedFlushAfterUnpairQueuesNothing(t *testing.T) {
	d, th, now := deliveryDaemon(t)
	queueFrom(t, d, th, 130, 7, now)
	queueFrom(t, d, th, 131, 7, now)
	d.ownerUser = 7
	if err := d.st.Set(d.ctx, "owner_user_id", "7"); err != nil {
		t.Fatal(err)
	}
	if err := d.st.Set(d.ctx, "owner_chat_id", "7"); err != nil {
		t.Fatal(err)
	}
	if _, err := Unpair(d.ctx, d.st); err != nil {
		t.Fatal(err)
	}
	d.joined(inbound.Joined{ThreadID: th.ID, UpdateIDs: []int64{130, 131}, Text: "one\n\ntwo"})
	qs, err := d.st.QueuedInbound(d.ctx, th.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(qs) != 0 {
		t.Errorf("queued after join flush post-unpair = %+v, want none", qs)
	}
	if _, ok, err := d.st.InboundByID(d.ctx, -130); err != nil || ok {
		t.Errorf("combined row exists: ok %v, err %v, want none", ok, err)
	}
	// The same account pairs again; nothing becomes eligible.
	d.ownerUser = 7
	d.dirty[th.ID] = true
	d.pump(now)
	if qs, err := d.st.QueuedInbound(d.ctx, th.ID); err != nil || len(qs) != 0 {
		t.Errorf("queued after same-account re-pair = %+v, %v, want none", qs, err)
	}
	if d.busy[th.ID] {
		t.Error("joined pre-unpair input started delivery after same-account re-pair")
	}
}

// Async producers (media transcription, control-panel sends) queue text
// after the update that started them. If unpair lands while one is in
// flight, its queued row must not be created after the sweep: the old
// daemon still holds the old owner in memory until it restarts.
func TestQueueTextAfterUnpairQueuesNothing(t *testing.T) {
	d, th, _ := deliveryDaemon(t)
	d.ownerUser, d.ownerChat = 7, 7
	if err := d.st.Set(d.ctx, "owner_user_id", "7"); err != nil {
		t.Fatal(err)
	}
	if err := d.st.Set(d.ctx, "owner_chat_id", "7"); err != nil {
		t.Fatal(err)
	}
	// Positive control: while paired, queueText queues.
	if !d.queueText(th.ID, 140, 0, "while paired", "text", inbound.ActText) {
		t.Fatal("queueText while paired returned false")
	}
	if got := inboundState(t, d, -140); got != store.InboundQueued {
		t.Fatalf("row while paired: state %q, want queued", got)
	}
	if _, err := Unpair(d.ctx, d.st); err != nil {
		t.Fatal(err)
	}
	// The sweep ended the paired row; a producer finishing after unpair
	// must not create a fresh one.
	if d.queueText(th.ID, 141, 0, "after unpair", "text", inbound.ActText) {
		t.Error("queueText after unpair returned true")
	}
	if _, ok, err := d.st.InboundByID(d.ctx, -141); err != nil || ok {
		t.Errorf("queued row created after unpair: ok %v, err %v, want none", ok, err)
	}
	qs, err := d.st.QueuedInbound(d.ctx, th.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(qs) != 0 {
		t.Errorf("queued after unpair = %+v, want none", qs)
	}
}

// The other surfaces that could bring old-owner input back after
// unpair, pinned one by one: recording a queued text update, restart
// recovery of a typing row, a persisted control-command binding, and
// repeating a producer for a row unpair already refused.
func TestUnpairSurfacesStayClosed(t *testing.T) {
	d, th, now := deliveryDaemon(t)
	d.ownerUser, d.ownerChat = 7, 7
	for k, v := range map[string]string{"owner_user_id": "7", "owner_chat_id": "7", ownerEpochKV: "0"} {
		if err := d.st.Set(d.ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}
	// A typing row and a queued control row with a persisted binding.
	queueFrom(t, d, th, 150, 7, now)
	if err := d.st.SetInboundState(d.ctx, 150, store.InboundTyping, "", now); err != nil {
		t.Fatal(err)
	}
	queueFrom(t, d, th, 151, 7, now)
	if !d.keepPending(151, ctlSet{conv: th.CurrentConversationID, name: "model", value: "x"}) {
		t.Fatal("keepPending failed")
	}
	if _, err := Unpair(d.ctx, d.st); err != nil {
		t.Fatal(err)
	}

	// Recording queued text from the old owner stores nothing, so the
	// joiner never sees it. Done-state dedupe history still stores.
	m := &telegram.Message{MessageID: 9, MessageThreadID: th.MessageThreadID,
		From: &telegram.User{ID: 7}, Chat: telegram.Chat{ID: 7}, Text: "after unpair"}
	if ok, err := d.record(telegram.Update{UpdateID: 152}, m, "text", m.Text, th.ID, store.InboundQueued); err != nil || ok {
		t.Errorf("record queued after unpair = %v, %v, want false, nil", ok, err)
	}
	if _, ok, err := d.st.InboundByID(d.ctx, 152); err != nil || ok {
		t.Errorf("queued row recorded after unpair: ok %v, err %v, want none", ok, err)
	}
	if ok, err := d.record(telegram.Update{UpdateID: 153}, m, "other", "", 0, store.InboundDone); err != nil || !ok {
		t.Errorf("record done after unpair = %v, %v, want true, nil", ok, err)
	}

	// Restart recovery does not move the refused typing row, and the
	// persisted control binding for the refused row is forgotten.
	if got, err := d.st.RecoverTyping(d.ctx, now); err != nil || len(got) != 0 {
		t.Errorf("RecoverTyping after unpair = %+v, %v, want none", got, err)
	}
	if got := inboundState(t, d, 150); got != store.InboundRefused {
		t.Errorf("typing row after recovery: state %q, want refused", got)
	}
	d.ctlPending = map[int64]ctlSet{}
	d.loadPending(d.ctx)
	if _, ok := d.ctlPending[151]; ok {
		t.Error("control binding restored for a refused row")
	}
	if _, ok, err := d.st.Get(d.ctx, ctlPendingKey(151)); err != nil || ok {
		t.Errorf("control binding kept for a refused row: ok %v, err %v", ok, err)
	}

	// Repeating a producer for a refused row, or queueing with nobody
	// paired, queues nothing and says so.
	if d.queueText(th.ID, 151, 0, "again", "text", inbound.ActText) {
		t.Error("queueText repeat of a refused row returned true")
	}
	d.ownerUser = 0
	if d.queueText(th.ID, 154, 0, "nobody paired", "text", inbound.ActText) {
		t.Error("queueText with nobody paired returned true")
	}
	if qs, err := d.st.QueuedInbound(d.ctx, th.ID); err != nil || len(qs) != 0 {
		t.Errorf("queued = %+v, %v, want none", qs, err)
	}
}
