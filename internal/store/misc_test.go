package store

import (
	"reflect"
	"testing"
	"time"
)

func TestProgress(t *testing.T) {
	s := newStore(t)
	th1, _ := topic(t, s, 1)
	th2, _ := topic(t, s, 2)
	if _, ok, err := s.Progress(ctx, th1.ID); ok || err != nil {
		t.Fatalf("%v %v", ok, err)
	}
	p := Progress{ThreadID: th1.ID, TurnKey: "t1", State: ProgressWaiting, StartedAt: t0}
	noErr(t, s.SaveProgress(ctx, p))
	got, ok, _ := s.Progress(ctx, th1.ID)
	if !ok || got.Rows != "[]" || got.TGMessageID != 0 || !got.EditedAt.IsZero() || !got.StartedAt.Equal(t0) {
		t.Fatalf("%+v", got)
	}
	p.State, p.TGMessageID, p.Headline, p.Rows, p.EditedAt = ProgressShown, 77, "Working", `["a","b"]`, t0.Add(time.Second)
	noErr(t, s.SaveProgress(ctx, p))
	got, _, _ = s.Progress(ctx, th1.ID)
	if !reflect.DeepEqual(got, p) {
		t.Fatalf("got %+v want %+v", got, p)
	}
	noErr(t, s.SaveProgress(ctx, Progress{ThreadID: th2.ID, TurnKey: "t2", State: ProgressUnknown, StartedAt: t0}))
	if all := must(s.AllProgress(ctx)); len(all) != 2 || all[0].ThreadID != th1.ID {
		t.Fatalf("%+v", all)
	}
	if err := s.SaveProgress(ctx, Progress{ThreadID: th1.ID, TurnKey: "t", State: ProgressShown, Rows: "not json", StartedAt: t0}); err == nil {
		t.Fatal("invalid JSON accepted")
	}
	noErr(t, s.DeleteProgress(ctx, th1.ID))
	noErr(t, s.DeleteProgress(ctx, th1.ID))
	if all := must(s.AllProgress(ctx)); len(all) != 1 {
		t.Fatalf("%+v", all)
	}
}

func TestAlerts(t *testing.T) {
	s := newStore(t)
	th, _ := topic(t, s, 1)
	opts := []AlertOption{{Label: "Yes", Keys: []string{"y", "Enter"}}, {Label: "No", Keys: []string{"n"}}}
	id := must(s.CreateAlert(ctx, Alert{ThreadID: th.ID, Kind: AlertPermission, ScreenHash: "h1", Options: opts, CreatedAt: t0}))
	id2 := must(s.CreateAlert(ctx, Alert{ThreadID: th.ID, Kind: AlertQuestion, ScreenHash: "h2", CreatedAt: t0}))
	a := must(s.Alert(ctx, id))
	if a.State != AlertOpen || !reflect.DeepEqual(a.Options, opts) || a.TGMessageID != 0 || !a.CreatedAt.Equal(t0) {
		t.Fatalf("%+v", a)
	}
	noErr(t, s.SetAlertMessage(ctx, id, 900))
	if a := must(s.Alert(ctx, id)); a.TGMessageID != 900 {
		t.Fatalf("%+v", a)
	}
	if open := must(s.OpenAlerts(ctx, th.ID)); len(open) != 2 || open[0].ID != id || open[1].ID != id2 {
		t.Fatalf("%+v", open)
	}
	noErr(t, s.SetAlertState(ctx, id, AlertAnswered))
	if open := must(s.OpenAlerts(ctx, th.ID)); len(open) != 1 || open[0].ID != id2 {
		t.Fatalf("%+v", open)
	}
	if len(must(s.Alert(ctx, id2)).Options) != 0 {
		t.Fatal("nil options should decode empty")
	}
	if err := s.SetAlertState(ctx, id, "bogus"); err == nil {
		t.Fatal("bad state accepted")
	}
}

func TestInboundTransitions(t *testing.T) {
	s := newStore(t)
	th, _ := topic(t, s, 1)
	other, _ := topic(t, s, 2)
	mk := func(id int64, thread int64, created time.Time) Inbound {
		return Inbound{UpdateID: id, ChatID: 100, MessageThreadID: 1, TGMessageID: id * 10, FromID: 7, Kind: "text",
			Body: "hi", BodyHash: "hash", ThreadID: thread, CreatedAt: created}
	}
	for _, in := range []Inbound{mk(3, th.ID, t0.Add(2*time.Second)), mk(1, th.ID, t0), mk(2, other.ID, t0), mk(4, th.ID, t0.Add(time.Second))} {
		if ok := must(s.InsertInbound(ctx, in)); !ok {
			t.Fatalf("update %d not inserted", in.UpdateID)
		}
	}
	if ok := must(s.InsertInbound(ctx, mk(1, th.ID, t0))); ok {
		t.Fatal("duplicate update_id inserted")
	}
	q := must(s.QueuedInbound(ctx, th.ID))
	if len(q) != 3 || q[0].UpdateID != 1 || q[1].UpdateID != 4 || q[2].UpdateID != 3 {
		t.Fatalf("queue order: %+v", q)
	}
	if q[0].State != InboundQueued || q[0].BodyHash != "hash" || q[0].TGMessageID != 10 || q[0].MessageThreadID != 1 {
		t.Fatalf("%+v", q[0])
	}

	noErr(t, s.SetInboundState(ctx, 1, InboundTyping, "", t0))
	noErr(t, s.SetInboundState(ctx, 4, InboundTyping, "", t0))
	if in, ok := must2(s.InboundByID(ctx, 4)); !ok || in.State != InboundTyping || in.ThreadID != th.ID {
		t.Fatalf("InboundByID(4) = %+v, %v", in, ok)
	}
	noErr(t, s.SetInboundBody(ctx, 4, `{"retry":"file"}`))
	if in, ok := must2(s.InboundByID(ctx, 4)); !ok || in.Body != `{"retry":"file"}` {
		t.Fatalf("updated inbound body = %+v, %v", in, ok)
	}
	noErr(t, s.SetInboundBody(ctx, 4, ""))
	if err := s.SetInboundBody(ctx, 99, "x"); err == nil {
		t.Fatal("setting the body of a missing update succeeded")
	}
	if _, ok := must2(s.InboundByID(ctx, 99)); ok {
		t.Fatal("InboundByID found a missing update")
	}
	if q := must(s.QueuedInbound(ctx, th.ID)); len(q) != 1 || q[0].UpdateID != 3 {
		t.Fatalf("%+v", q)
	}
	// Delivered and acked.
	d1 := t0.Add(10 * time.Second)
	noErr(t, s.SetInboundState(ctx, 1, InboundDelivered, "", d1))
	noErr(t, s.SetInboundState(ctx, 3, InboundRefused, "agent busy", t0))
	got := must(s.DeliveredSince(ctx, th.ID, t0))
	if len(got) != 1 || got[0].UpdateID != 1 || !got[0].DeliveredAt.Equal(d1) {
		t.Fatalf("%+v", got)
	}
	if got := must(s.DeliveredSince(ctx, th.ID, d1.Add(time.Millisecond))); len(got) != 0 {
		t.Fatalf("since filter: %+v", got)
	}
	if got := must(s.DeliveredSince(ctx, other.ID, t0)); len(got) != 0 {
		t.Fatalf("topic filter: %+v", got)
	}
	noErr(t, s.AckInbound(ctx, 1, "claude:s:u1"))
	if got := must(s.DeliveredSince(ctx, th.ID, t0)); len(got) != 0 {
		t.Fatalf("acked row still delivered: %+v", got)
	}
	acked := must(queryInbound(ctx, s.db, `WHERE update_id=1`))[0]
	if acked.State != InboundAcked || acked.AckedEventKey != "claude:s:u1" {
		t.Fatalf("%+v", acked)
	}
	refused := must(queryInbound(ctx, s.db, `WHERE update_id=3`))[0]
	if refused.State != InboundRefused || refused.Reason != "agent busy" {
		t.Fatalf("%+v", refused)
	}
	if err := s.AckInbound(ctx, 999, "k"); err == nil {
		t.Fatal("ack of a missing update succeeded")
	}
	if err := s.SetInboundState(ctx, 1, "bogus", "", t0); err == nil {
		t.Fatal("bad state accepted")
	}
}

func TestRecoverTyping(t *testing.T) {
	s := newStore(t)
	th, _ := topic(t, s, 1)
	for id, st := range map[int64]string{1: InboundTyping, 2: InboundQueued, 3: InboundTyping, 4: InboundDelivered} {
		_, err := s.InsertInbound(ctx, Inbound{UpdateID: id, ChatID: 1, FromID: 1, Kind: "text", Body: "b", ThreadID: th.ID, State: st, CreatedAt: t0})
		noErr(t, err)
	}
	got := must(s.RecoverTyping(ctx, t0))
	if len(got) != 2 || got[0].UpdateID != 1 || got[1].UpdateID != 3 || got[0].State != InboundUnknown {
		t.Fatalf("%+v", got)
	}
	var states []string
	for _, in := range must(queryInbound(ctx, s.db, `ORDER BY update_id`)) {
		states = append(states, in.State)
	}
	want := []string{InboundUnknown, InboundQueued, InboundUnknown, InboundDelivered}
	if !reflect.DeepEqual(states, want) {
		t.Fatalf("states %v want %v", states, want)
	}
	if again := must(s.RecoverTyping(ctx, t0)); len(again) != 0 {
		t.Fatalf("%+v", again)
	}
}

// The joined row and the end of its parts are one change: after it, only the
// joined row waits to be typed.
func TestJoinInbound(t *testing.T) {
	s := newStore(t)
	th, _ := topic(t, s, 1)
	for _, id := range []int64{1, 2} {
		in := Inbound{UpdateID: id, ChatID: 100, MessageThreadID: 1, FromID: 7, Kind: "text", Body: "part", ThreadID: th.ID, CreatedAt: t0}
		if ok := must(s.InsertInbound(ctx, in)); !ok {
			t.Fatalf("update %d not inserted", id)
		}
	}
	joined := Inbound{UpdateID: -1, ChatID: 100, MessageThreadID: 1, FromID: 7, Kind: "text", Body: "part\n\npart", ThreadID: th.ID, CreatedAt: t0}
	if ok := must(s.JoinInbound(ctx, joined, []int64{1, 2})); !ok {
		t.Fatal("joined row not inserted")
	}
	q := must(s.QueuedInbound(ctx, th.ID))
	if len(q) != 1 || q[0].UpdateID != -1 || q[0].Body != "part\n\npart" {
		t.Fatalf("queue = %+v, want only the joined row", q)
	}
	for _, id := range []int64{1, 2} {
		rows := must(queryInbound(ctx, s.db, `WHERE update_id=?`, id))
		if len(rows) != 1 || rows[0].State != InboundDone || rows[0].Reason != "joined" {
			t.Fatalf("update %d = %+v, want done (joined)", id, rows)
		}
	}
	if ok := must(s.JoinInbound(ctx, joined, []int64{1, 2})); ok {
		t.Fatal("the joined row was inserted twice")
	}
}

// A join whose parts were refused before the flush (unpair ends queued
// rows in its transaction) must not create a fresh queued row: every
// source update has to match one queued row, or the whole join rolls
// back, including a part that was still queued.
func TestJoinInboundRefusedPartsRollBack(t *testing.T) {
	s := newStore(t)
	th, _ := topic(t, s, 1)
	for _, id := range []int64{1, 2} {
		in := Inbound{UpdateID: id, ChatID: 100, MessageThreadID: 1, FromID: 7, Kind: "text", Body: "part", ThreadID: th.ID, CreatedAt: t0}
		if ok := must(s.InsertInbound(ctx, in)); !ok {
			t.Fatalf("update %d not inserted", id)
		}
	}
	// Unpair refuses one part before the buffered join flushes.
	noErr(t, s.SetInboundState(ctx, 2, InboundRefused, "unpaired", t0))
	joined := Inbound{UpdateID: -1, ChatID: 100, MessageThreadID: 1, FromID: 7, Kind: "text", Body: "part\n\npart", ThreadID: th.ID, CreatedAt: t0}
	if ok := must(s.JoinInbound(ctx, joined, []int64{1, 2})); ok {
		t.Fatal("joined row inserted from a refused part")
	}
	if _, ok := must2(s.InboundByID(ctx, -1)); ok {
		t.Fatal("combined row exists after a rolled-back join")
	}
	// The rollback leaves both parts as they were: one still queued,
	// one refused. Nothing new is eligible to type.
	q := must(s.QueuedInbound(ctx, th.ID))
	if len(q) != 1 || q[0].UpdateID != 1 {
		t.Fatalf("queue = %+v, want only the untouched first part", q)
	}
	if in, _ := must2(s.InboundByID(ctx, 2)); in.State != InboundRefused || in.Reason != "unpaired" {
		t.Fatalf("refused part = %+v, want refused/unpaired", in)
	}
	// Both parts refused, as a full unpair sweep leaves them: still no
	// combined row, and the queue is empty.
	noErr(t, s.SetInboundState(ctx, 1, InboundRefused, "unpaired", t0))
	if ok := must(s.JoinInbound(ctx, joined, []int64{1, 2})); ok {
		t.Fatal("joined row inserted from refused parts")
	}
	if q := must(s.QueuedInbound(ctx, th.ID)); len(q) != 0 {
		t.Fatalf("queue = %+v, want empty", q)
	}
}

// Terminal rows stay terminal, and the conditional writes the wait and
// retry paths use cannot resurrect a row unpair refused between the
// caller's check and its write.
func TestInboundTerminalStatesAreFinal(t *testing.T) {
	s := newStore(t)
	th, _ := topic(t, s, 1)
	for id, st := range map[int64]string{
		1: InboundRefused, 2: InboundExpired, 3: InboundDone,
		4: InboundDelivered, 5: InboundAcked, 6: InboundUnknown,
	} {
		_, err := s.InsertInbound(ctx, Inbound{UpdateID: id, ChatID: 1, FromID: 1, Kind: "text", Body: "b", ThreadID: th.ID, State: st, Reason: "unpaired", CreatedAt: t0})
		noErr(t, err)
		if err := s.SetInboundState(ctx, id, InboundQueued, "agent busy, waiting", t0); err == nil {
			t.Fatalf("%s row requeued", st)
		}
		if in, ok, _ := s.InboundByID(ctx, id); !ok || in.State != st || in.Reason != "unpaired" {
			t.Fatalf("%s row changed: %+v", st, in)
		}
		// Rewriting the same state still works.
		noErr(t, s.SetInboundState(ctx, id, st, "unpaired", t0))
	}
	// Live rows still move freely.
	_, err := s.InsertInbound(ctx, Inbound{UpdateID: 7, ChatID: 1, FromID: 1, Kind: "text", Body: "b", ThreadID: th.ID, State: InboundQueued, CreatedAt: t0})
	noErr(t, err)
	noErr(t, s.SetInboundState(ctx, 7, InboundTyping, "", t0))
	noErr(t, s.SetInboundState(ctx, 7, InboundQueued, "agent busy, waiting", t0))
	noErr(t, s.SetInboundState(ctx, 7, InboundRefused, "unpaired", t0))
}

// The wait write is conditional on the row still being queued, and the
// retry write on it still being typing. Interleaving unpair's refusal
// between the check and either write leaves nothing eligible.
func TestSetInboundStateIfGuardsWaitAndRetry(t *testing.T) {
	s := newStore(t)
	th, _ := topic(t, s, 1)
	insert := func(id int64, state string) {
		_, err := s.InsertInbound(ctx, Inbound{UpdateID: id, ChatID: 1, FromID: 7, Kind: "text", Body: "b", ThreadID: th.ID, State: state, CreatedAt: t0})
		noErr(t, err)
	}
	// Positive controls: wait on a queued row, retry on a typing row.
	insert(1, InboundQueued)
	if ok := must(s.SetInboundStateIf(ctx, 1, InboundQueued, "wait-noticed", t0, InboundQueued)); !ok {
		t.Fatal("wait write on a queued row did not apply")
	}
	insert(2, InboundTyping)
	if ok := must(s.SetInboundStateIf(ctx, 2, InboundQueued, "", t0, InboundTyping)); !ok {
		t.Fatal("retry write on a typing row did not apply")
	}
	// A wait write must not requeue a row that has moved to typing.
	insert(3, InboundTyping)
	if ok := must(s.SetInboundStateIf(ctx, 3, InboundQueued, "wait-noticed", t0, InboundQueued)); ok {
		t.Fatal("wait write applied to a typing row")
	}
	// Unpair interleaved: both rows are refused after the caller
	// checked them, so neither write applies and neither row is queued.
	for _, id := range []int64{1, 3} {
		noErr(t, s.SetInboundState(ctx, id, InboundRefused, "unpaired", t0))
	}
	if ok := must(s.SetInboundStateIf(ctx, 1, InboundQueued, "wait-noticed", t0, InboundQueued)); ok {
		t.Fatal("stale wait undid a refusal")
	}
	if ok := must(s.SetInboundStateIf(ctx, 3, InboundQueued, "", t0, InboundTyping)); ok {
		t.Fatal("stale retry undid a refusal")
	}
	for _, id := range []int64{1, 3} {
		if in, _ := must2(s.InboundByID(ctx, id)); in.State != InboundRefused {
			t.Fatalf("row %d = %+v, want refused", id, in)
		}
	}
}

// Queued input inserts only while the condition (the paired owner)
// still holds in the store, so a producer finishing after unpair
// cannot create a fresh queued row after the sweep.
func TestInsertInboundIf(t *testing.T) {
	s := newStore(t)
	th, _ := topic(t, s, 1)
	in := Inbound{UpdateID: 1, ChatID: 7, FromID: 7, Kind: "text", Body: "b", ThreadID: th.ID, CreatedAt: t0}
	// No owner stored: nothing inserts.
	if ok := must(s.InsertInboundIf(ctx, in, "owner_user_id", "7")); ok {
		t.Fatal("inserted with no owner stored")
	}
	noErr(t, s.Set(ctx, "owner_user_id", "7"))
	if ok := must(s.InsertInboundIf(ctx, in, "owner_user_id", "7")); !ok {
		t.Fatal("not inserted while the owner matches")
	}
	// A repeat is still a repeat.
	if ok := must(s.InsertInboundIf(ctx, in, "owner_user_id", "7")); ok {
		t.Fatal("inserted twice")
	}
	// A different owner, and then no owner (unpair): nothing inserts.
	in.UpdateID = 2
	if ok := must(s.InsertInboundIf(ctx, in, "owner_user_id", "8")); ok {
		t.Fatal("inserted for a different owner")
	}
	noErr(t, s.Delete(ctx, "owner_user_id"))
	if ok := must(s.InsertInboundIf(ctx, in, "owner_user_id", "7")); ok {
		t.Fatal("inserted after the owner was deleted")
	}
	if _, ok := must2(s.InboundByID(ctx, 2)); ok {
		t.Fatal("row exists after conditional inserts were refused")
	}
	// Same owner restored under a new pairing epoch: a producer still
	// holding the old epoch must not insert.
	noErr(t, s.Set(ctx, "owner_user_id", "7"))
	noErr(t, s.Set(ctx, "owner_epoch", "2"))
	in.UpdateID = 3
	if ok := must(s.InsertInboundIf(ctx, in, "owner_user_id", "7", "owner_epoch", "1")); ok {
		t.Fatal("inserted under a stale pairing epoch")
	}
	if ok := must(s.InsertInboundIf(ctx, in, "owner_user_id", "7", "owner_epoch", "2")); !ok {
		t.Fatal("not inserted under the current pairing epoch")
	}
}
