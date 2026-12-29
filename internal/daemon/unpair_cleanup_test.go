package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"rex-tg/internal/agents"
	"rex-tg/internal/config"
	"rex-tg/internal/sender"
	"rex-tg/internal/store"
	"rex-tg/internal/telegram"
	"rex-tg/internal/telegram/tgtest"
)

// cleanupDaemon is a storeDaemon whose sender exists (Wake and Call work)
// but does not run unless the test starts it.
func cleanupDaemon(t *testing.T) (*daemon, *tgtest.Server) {
	t.Helper()
	d := storeDaemon(t)
	srv := tgtest.New(t)
	d.snd = sender.New(d.st, srv.Client(), sender.Options{})
	d.reminders = map[int64]*reminder{}
	d.deadlines = map[int64]alertDeadline{}
	d.events = make(chan any, 16)
	// The short waits testTiming uses for these paths (that var lives in
	// the daemon_test package, which these internal tests cannot see):
	// no test here waits through a production delay.
	d.timing = Timing{RemindCheck: 50 * time.Millisecond, DeadlineWarn: 400 * time.Millisecond}.withDefaults()
	d.now = time.Now
	return d, srv
}

func cleanupTopic(t *testing.T, d *daemon, chat, topic int64) store.Thread {
	t.Helper()
	ctx := context.Background()
	conv, err := d.st.UpsertConversation(ctx, store.Conversation{
		Runtime: agents.Claude, NativeID: fmt.Sprintf("cleanup-%d-%d", chat, topic),
		Transcript: "/tmp/cleanup.jsonl", FirstSeenAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	th, err := d.st.LinkTopic(ctx, chat, topic, conv.ID, "topic", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return th
}

// setOwner seeds a paired owner the way pairing writes it: both keys.
func setOwner(t *testing.T, d *daemon, user, chat int64) {
	t.Helper()
	for k, v := range map[string]int64{"owner_user_id": user, "owner_chat_id": chat} {
		if err := d.st.Set(context.Background(), k, fmt.Sprint(v)); err != nil {
			t.Fatal(err)
		}
	}
}

// A due reminder for an alert in a previous owner's topic is skipped, and
// its reminder state is kept as it was: deleting it would reset the count
// and the reminder would be sent again if the same account pairs again.
// The paired owner's due reminder still goes out.
func TestRemindersSkipPreviousOwnerTopics(t *testing.T) {
	d, srv := cleanupDaemon(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	d.ctx = ctx
	go func() { _ = d.snd.Run(ctx) }()
	d.cfg.Alerts.RemindAfter = config.Duration{Duration: time.Minute}
	d.cfg.Alerts.Reminders = 3
	const oldChat, newChat = 1000, 2000
	setOwner(t, d, 2001, newChat)
	now := time.Now()

	mkAlert := func(th store.Thread, msg int64) int64 {
		id, err := d.st.CreateAlert(context.Background(), store.Alert{
			ThreadID: th.ID, Kind: "permission", TGMessageID: msg,
			CreatedAt: now.Add(-time.Hour),
		})
		if err != nil {
			t.Fatal(err)
		}
		// One reminder already claimed, due again: the count must survive.
		state := fmt.Sprintf("1:%d:%d:%d", th.ChatID, msg+1, now.Add(-2*time.Minute).Unix())
		if err := d.st.Set(context.Background(), remindKey(id), state); err != nil {
			t.Fatal(err)
		}
		return id
	}
	oldAlert := mkAlert(cleanupTopic(t, d, oldChat, 11), 501)
	newAlert := mkAlert(cleanupTopic(t, d, newChat, 12), 601)
	// A deadline reminder due in the old owner's topic is skipped too,
	// and the paired owner's deadline reminder still goes out. The
	// deadline is half a DeadlineWarn away, so the reminder is due now
	// whatever the timing values are.
	mkDeadline := func(chat, topic, msg int64) int64 {
		id, err := d.st.CreateAlert(context.Background(), store.Alert{
			ThreadID: cleanupTopic(t, d, chat, topic).ID, Kind: "permission",
			TGMessageID: msg, CreatedAt: now.Add(-time.Hour),
		})
		if err != nil {
			t.Fatal(err)
		}
		d.deadlines[id] = alertDeadline{at: now.Add(d.timing.DeadlineWarn / 2), agent: "pi"}
		return id
	}
	deadlineAlert := mkDeadline(oldChat, 13, 701)
	newDeadlineAlert := mkDeadline(newChat, 14, 801)

	d.tickReminders(now)

	if r := d.reminders[deadlineAlert]; r == nil || r.n != 0 || r.busy {
		t.Fatalf("old owner's deadline reminder = %+v, want unclaimed", r)
	}
	if _, ok, _ := d.st.Get(context.Background(), remindKey(deadlineAlert)); ok {
		t.Fatal("old owner's deadline reminder state was saved; it was claimed")
	}

	if r := d.reminders[oldAlert]; r == nil || r.n != 1 || r.busy {
		t.Fatalf("old owner's reminder = %+v, want the kept claim (n=1, not busy)", r)
	}
	want := fmt.Sprintf("1:%d:%d:%d", oldChat, 502, now.Add(-2*time.Minute).Unix())
	if v, ok, _ := d.st.Get(context.Background(), remindKey(oldAlert)); !ok || v != want {
		t.Fatalf("old owner's reminder state = %q, %v, want %q kept", v, ok, want)
	}
	// The paired owner's reminders, regular and deadline, are claimed
	// and posted.
	deadline := time.Now().Add(5 * time.Second)
	for {
		regular, deadlineReminder := false, false
		for _, m := range srv.Messages(newChat) {
			if m.FromBot && strings.Contains(m.Text, "Still waiting for your answer") {
				regular = true
			}
			if m.FromBot && strings.Contains(m.Text, "to answer the prompt above") {
				deadlineReminder = true
			}
		}
		if regular && deadlineReminder {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the paired owner's reminders were not both posted: regular=%v deadline=%v", regular, deadlineReminder)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if r := d.reminders[newAlert]; r == nil || r.n != 2 {
		t.Fatalf("paired owner's reminder = %+v, want n=2 claimed", r)
	}
	if r := d.reminders[newDeadlineAlert]; r == nil || r.n != 1 {
		t.Fatalf("paired owner's deadline reminder = %+v, want n=1 claimed", r)
	}
	for _, m := range srv.Messages(oldChat) {
		if m.FromBot {
			t.Fatalf("a reminder went to the previous owner's chat: %+v", m)
		}
	}
}

// Unpair ends the pending parts of queued notices (rex-tg's own messages)
// in the same transaction. Parts already sending or of unknown outcome are
// left alone, and so are part-notices and mirrored agent output.
func TestUnpairEndsPendingNoticeParts(t *testing.T) {
	d, _ := cleanupDaemon(t)
	ctx := context.Background()
	setOwner(t, d, 1001, 1000)

	enqueue := func(topic int64, kind, key string, parts int) int64 {
		th := cleanupTopic(t, d, 1000, topic)
		it := store.OutboxItem{ThreadID: th.ID, Key: key, Kind: kind}
		for i := 0; i < parts; i++ {
			it.Parts = append(it.Parts, store.PartContent{Content: "text", Format: store.FormatHTML})
		}
		id, _, err := d.st.Enqueue(ctx, it)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	notice := enqueue(21, "notice", "reply:1:help", 2)
	mixed := enqueue(22, "notice", "reply:2:help", 2)
	if ok, err := d.st.ClaimPart(ctx, mixed, 0, -1); err != nil || !ok {
		t.Fatalf("claim mixed part: %v, %v", ok, err)
	}
	unknown := enqueue(23, "notice", "reply:3:help", 1)
	if err := d.st.MarkPartUnknown(ctx, unknown, 0); err != nil {
		t.Fatal(err)
	}
	partNotice := enqueue(24, "part-notice", "notice:unknown:1:0", 1)
	answer := enqueue(25, "answer", "session:1", 1)
	sent := enqueue(26, "notice", "reply:4:help", 1)
	if err := d.st.MarkPartSent(ctx, sent, 0, 777); err != nil {
		t.Fatal(err)
	}
	// Paired-owner control: while the owner is still paired, a queued
	// notice is pending and offered to the sender as usual.
	control := enqueue(27, "notice", "reply:5:help", 1)
	fileRetry := enqueue(28, "file-retry", "file-retry:81:0", 1)
	fileRetrySending := enqueue(29, "file-retry", "file-retry:82:0", 1)
	fileRetryUnknown := enqueue(30, "file-retry", "file-retry:83:0", 1)
	if err := d.st.MarkPartUnknown(ctx, fileRetryUnknown, 0); err != nil {
		t.Fatal(err)
	}
	if ok, err := d.st.ClaimPart(ctx, fileRetrySending, 0, -1); err != nil || !ok {
		t.Fatalf("claim file-retry part: %v, %v", ok, err)
	}
	next, err := d.st.NextParts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	offeredBefore := false
	for _, p := range next {
		if p.OutboxID == control {
			offeredBefore = true
		}
	}
	if !offeredBefore {
		t.Fatal("paired owner's queued notice was not offered to the sender before unpair")
	}

	if was, err := Unpair(ctx, d.st); err != nil || !was {
		t.Fatalf("Unpair = %v, %v", was, err)
	}

	partState := func(id int64, part int) string {
		p, err := d.st.Part(ctx, id, part)
		if err != nil {
			t.Fatal(err)
		}
		return p.State
	}
	for _, c := range []struct {
		what string
		id   int64
		part int
		want string
	}{
		{"pending notice part 0", notice, 0, store.OutboxFailed},
		{"pending notice part 1", notice, 1, store.OutboxFailed},
		{"sending notice part", mixed, 0, store.OutboxSending},
		{"pending part behind a sending one", mixed, 1, store.OutboxFailed},
		{"unknown notice part", unknown, 0, store.OutboxUnknown},
		{"part-notice part", partNotice, 0, store.OutboxPending},
		{"mirrored answer part", answer, 0, store.OutboxPending},
		{"sent notice part", sent, 0, store.OutboxSent},
		{"paired-owner control notice part", control, 0, store.OutboxFailed},
		{"pending file-retry part", fileRetry, 0, store.OutboxFailed},
		{"sending file-retry part", fileRetrySending, 0, store.OutboxSending},
		{"unknown file-retry part", fileRetryUnknown, 0, store.OutboxUnknown},
	} {
		if got := partState(c.id, c.part); got != c.want {
			t.Errorf("%s = %q, want %q", c.what, got, c.want)
		}
	}
	frRow, err := d.st.OutboxRow(ctx, fileRetry)
	if err != nil {
		t.Fatal(err)
	}
	if frRow.State != store.OutboxFailed || frRow.LastError == "" {
		t.Errorf("ended file-retry row = state %q, last error %q, want failed with a reason", frRow.State, frRow.LastError)
	}
	row, err := d.st.OutboxRow(ctx, notice)
	if err != nil {
		t.Fatal(err)
	}
	if row.State != store.OutboxFailed || row.LastError == "" {
		t.Errorf("ended notice row = state %q, last error %q, want failed with a reason", row.State, row.LastError)
	}
	// The mixed row reads failed while its sending part is still in
	// flight; the sender reads parts, so that part settles on its own.
	if mixedRow, err := d.st.OutboxRow(ctx, mixed); err != nil || mixedRow.State != store.OutboxFailed {
		t.Errorf("mixed notice row = %q, %v, want failed", mixedRow.State, err)
	}
	// The sender reads parts: the ended notice is never offered again,
	// while the mirrored answer and the part-notice still are.
	next, err = d.st.NextParts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	offered := map[int64]bool{}
	for _, p := range next {
		offered[p.OutboxID] = true
	}
	if offered[notice] || offered[control] || offered[fileRetry] {
		t.Error("ended notice is still offered to the sender")
	}
	if !offered[answer] || !offered[partNotice] {
		t.Errorf("mirrored answer offered=%v, part-notice offered=%v, want both", offered[answer], offered[partNotice])
	}
}

// A reply queued after unpair (the old daemon still running) for a topic
// of the previous owner is dropped, so the cleanup above cannot be undone
// by a fresh notice. The paired owner's reply still queues.
func TestReplyTopicDropsPreviousOwnerTopics(t *testing.T) {
	d, _ := cleanupDaemon(t)
	ctx := context.Background()
	const oldChat, newChat = 1000, 2000
	setOwner(t, d, 2001, newChat)
	oldTh := cleanupTopic(t, d, oldChat, 31)
	newTh := cleanupTopic(t, d, newChat, 32)

	d.replyTopic(oldTh, "9:help", "for the old owner")
	if _, ok, err := d.st.OutboxIDByKey(ctx, oldTh.ID, "reply:9:help"); err != nil || ok {
		t.Fatalf("reply for the previous owner queued: %v, %v", ok, err)
	}
	d.replyTopic(newTh, "9:help", "for the paired owner")
	if _, ok, err := d.st.OutboxIDByKey(ctx, newTh.ID, "reply:9:help"); err != nil || !ok {
		t.Fatalf("reply for the paired owner not queued: %v, %v", ok, err)
	}
	// Nobody paired: no topic is the owner's, so replies drop too.
	for _, k := range []string{"owner_user_id", "owner_chat_id"} {
		if err := d.st.Delete(ctx, k); err != nil {
			t.Fatal(err)
		}
	}
	d.replyTopic(newTh, "10:help", "for nobody")
	if _, ok, err := d.st.OutboxIDByKey(ctx, newTh.ID, "reply:10:help"); err != nil || ok {
		t.Fatalf("reply queued while nobody is paired: %v, %v", ok, err)
	}
}

// Startup recovery of interrupted voice/file work in a previous owner's
// topic clears the marker and queues nothing there, without failing
// startup. The paired owner's interrupted work still gets its notices.
func TestRecoverMediaWorkSkipsPreviousOwnerTopics(t *testing.T) {
	d, _ := cleanupDaemon(t)
	ctx := context.Background()
	const oldChat, newChat = 1000, 2000
	setOwner(t, d, 2001, newChat)
	oldTh := cleanupTopic(t, d, oldChat, 41)
	newTh := cleanupTopic(t, d, newChat, 42)

	retryBody, err := encodeFileRetry(fileRetry{FileID: "f1", Name: "a.jpg", Size: 3})
	if err != nil {
		t.Fatal(err)
	}
	seed := func(updateID int64, th store.Thread, kind, body string) {
		if _, err := d.st.InsertInbound(ctx, store.Inbound{
			UpdateID: updateID, ChatID: th.ChatID, MessageThreadID: th.MessageThreadID,
			TGMessageID: updateID + 1, FromID: th.ChatID, ThreadID: th.ID,
			Kind: kind, State: store.InboundDone, Body: body, CreatedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	seed(9101, oldTh, "voice", voicePendingBody)
	seed(9103, oldTh, "file", retryBody)
	seed(9105, newTh, "voice", voicePendingBody)
	seed(9107, newTh, "file", retryBody)

	if err := d.recoverMediaWork(ctx); err != nil {
		t.Fatalf("recoverMediaWork = %v, want startup to continue", err)
	}
	body := func(updateID int64) string {
		in, ok, err := d.st.InboundByID(ctx, updateID)
		if err != nil || !ok {
			t.Fatalf("inbound %d: %v, %v", updateID, ok, err)
		}
		return in.Body
	}
	if body(9101) != "" || body(9103) != "" {
		t.Errorf("previous owner's markers kept: voice %q, file %q, want both cleared", body(9101), body(9103))
	}
	if _, ok, _ := d.st.OutboxIDByKey(ctx, oldTh.ID, "voice-interrupted:9101"); ok {
		t.Error("voice notice queued for the previous owner")
	}
	if _, ok, _ := d.st.OutboxIDByKey(ctx, oldTh.ID, "file-retry:9103:0"); ok {
		t.Error("file retry notice queued for the previous owner")
	}
	if _, ok, _ := d.st.OutboxIDByKey(ctx, newTh.ID, "voice-interrupted:9105"); !ok {
		t.Error("voice notice not queued for the paired owner")
	}
	if _, ok, _ := d.st.OutboxIDByKey(ctx, newTh.ID, "file-retry:9107:0"); !ok {
		t.Error("file retry notice not queued for the paired owner")
	}
	if body(9107) == "" {
		t.Error("paired owner's file retry marker cleared; the retry button needs it")
	}
}

// The reply and media-recovery inserts are conditional on the owner still
// being paired, in the insert's own transaction: an unpair (or a
// different account pairing) between the caller's owner check and the
// insert queues nothing behind the unpair cleanup. The same account
// pairing again queues as before.
func TestConditionalEnqueueAfterUnpair(t *testing.T) {
	d, _ := cleanupDaemon(t)
	ctx := context.Background()
	const chat = 2000
	setOwner(t, d, 2001, chat)
	th := cleanupTopic(t, d, chat, 51)
	if _, err := d.st.InsertInbound(ctx, store.Inbound{
		UpdateID: 9201, ChatID: chat, MessageThreadID: th.MessageThreadID,
		TGMessageID: 9202, FromID: 2001, ThreadID: th.ID,
		Kind: "voice", State: store.InboundDone, Body: voicePendingBody, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	reply := store.OutboxItem{
		ThreadID: th.ID, Key: "reply:11:help", Kind: "notice", Silent: true,
		Parts: []store.PartContent{{Content: "hi", Format: store.FormatHTML}},
	}
	voice := store.OutboxItem{
		ThreadID: th.ID, Key: "voice-interrupted:9201", Kind: "notice", Silent: true,
		Parts: []store.PartContent{{Content: voiceInterruptedText, Format: store.FormatHTML}},
	}

	// The check passes, then unpair lands before the insert.
	if !d.ownerTopic(ctx, th) {
		t.Fatal("paired owner's topic not recognised")
	}
	if was, err := Unpair(ctx, d.st); err != nil || !was {
		t.Fatalf("Unpair = %v, %v", was, err)
	}
	if _, _, owner, err := d.st.EnqueueIfOwnerChat(ctx, reply, chat); err != nil || owner {
		t.Fatalf("conditional reply after unpair: owner=%v err=%v, want refused", owner, err)
	}
	if _, ok, err := d.st.OutboxIDByKey(ctx, th.ID, reply.Key); err != nil || ok {
		t.Fatalf("reply queued behind the unpair cleanup: %v, %v", ok, err)
	}
	if _, _, owner, err := d.st.EnqueueWithInboundBodyIfOwnerChat(ctx, 9201, "", voice, chat); err != nil || owner {
		t.Fatalf("conditional voice notice after unpair: owner=%v err=%v, want refused", owner, err)
	}
	if in, ok, err := d.st.InboundByID(ctx, 9201); err != nil || !ok || in.Body != voicePendingBody {
		t.Fatalf("refused voice notice changed the marker: %q, %v, %v", in.Body, ok, err)
	}
	// A different account paired is refused the same way.
	setOwner(t, d, 3001, 3000)
	if _, _, owner, err := d.st.EnqueueIfOwnerChat(ctx, reply, chat); err != nil || owner {
		t.Fatalf("conditional reply for a previous owner: owner=%v err=%v, want refused", owner, err)
	}
	// The same account pairs again: both queue, and the voice marker
	// clears in the same transaction as its notice.
	setOwner(t, d, 2001, chat)
	if _, inserted, owner, err := d.st.EnqueueIfOwnerChat(ctx, reply, chat); err != nil || !owner || !inserted {
		t.Fatalf("conditional reply while paired: inserted=%v owner=%v err=%v, want queued", inserted, owner, err)
	}
	if _, inserted, owner, err := d.st.EnqueueWithInboundBodyIfOwnerChat(ctx, 9201, "", voice, chat); err != nil || !owner || !inserted {
		t.Fatalf("conditional voice notice while paired: inserted=%v owner=%v err=%v, want queued", inserted, owner, err)
	}
	if in, ok, err := d.st.InboundByID(ctx, 9201); err != nil || !ok || in.Body != "" {
		t.Fatalf("paired voice notice left the marker: %q, %v, %v", in.Body, ok, err)
	}
}

// A reminder claimed by the tick just before unpair must not post from
// its worker afterwards: the worker rechecks the stored owner, sends
// nothing, and gives the claim back so the count survives.
func TestReminderWorkerRechecksOwner(t *testing.T) {
	d, srv := cleanupDaemon(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	d.ctx = ctx
	go func() { _ = d.snd.Run(ctx) }()
	const oldChat, newChat = 1000, 2000
	setOwner(t, d, 2001, newChat) // the old owner has already unpaired
	th := cleanupTopic(t, d, oldChat, 61)
	now := time.Now()
	alertID, err := d.st.CreateAlert(ctx, store.Alert{
		ThreadID: th.ID, Kind: "permission", TGMessageID: 501,
		CreatedAt: now.Add(-time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	// The tick claimed reminder 2 while the old owner was still paired.
	prev := now.Add(-2 * time.Minute)
	d.reminders[alertID] = &reminder{n: 2, busy: true, prev: prev, last: now}
	d.sendReminder(th, store.Alert{ID: alertID, ThreadID: th.ID, TGMessageID: 501, CreatedAt: now.Add(-time.Hour)},
		2, now, oldChat, 502, "")

	select {
	case ev := <-d.events:
		e, ok := ev.(evReminder)
		if !ok || e.alert != alertID || !e.notSent {
			t.Fatalf("worker event = %+v, want evReminder notSent for the alert", ev)
		}
		d.onReminder(e)
	case <-time.After(5 * time.Second):
		t.Fatal("reminder worker never reported back")
	}
	if r := d.reminders[alertID]; r.n != 1 || r.busy || !r.last.Equal(prev) {
		t.Fatalf("reminder after worker recheck = %+v, want the claim given back (n=1, not busy)", r)
	}
	// The previous reminder message was not deleted, so its number must
	// survive: rex-tg still has to delete it when the alert closes.
	if r := d.reminders[alertID]; r.chat != oldChat || r.msg != 502 {
		t.Fatalf("reminder after worker recheck forgot the previous message: chat=%d msg=%d, want %d/502", r.chat, r.msg, oldChat)
	}
	for _, m := range srv.Messages(oldChat) {
		if m.FromBot {
			t.Fatalf("a reminder went to the previous owner's chat: %+v", m)
		}
	}
}

// A store read error while checking whose topic interrupted media work
// belongs to must not clear the marker: it may be the paired owner's,
// and clearing it loses the retry for good. Startup still continues, and
// the next start with a readable owner recovers as usual. Nobody paired
// is not an error.
func TestRecoverMediaWorkKeepsMarkerOnOwnerReadError(t *testing.T) {
	d, _ := cleanupDaemon(t)
	ctx := context.Background()
	const chat = 2000
	setOwner(t, d, 2001, chat)
	th := cleanupTopic(t, d, chat, 71)
	retryBody, err := encodeFileRetry(fileRetry{FileID: "f1", Name: "a.jpg", Size: 3})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.st.InsertInbound(ctx, store.Inbound{
		UpdateID: 9301, ChatID: chat, MessageThreadID: th.MessageThreadID,
		TGMessageID: 9302, FromID: 2001, ThreadID: th.ID,
		Kind: "file", State: store.InboundDone, Body: retryBody, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	body := func() string {
		in, ok, err := d.st.InboundByID(ctx, 9301)
		if err != nil || !ok {
			t.Fatalf("inbound 9301: %v, %v", ok, err)
		}
		return in.Body
	}

	// A corrupt stored owner chat is a read error, not "no owner".
	if err := d.st.Set(ctx, "owner_chat_id", "bogus"); err != nil {
		t.Fatal(err)
	}
	if owner, err := d.ownerTopicErr(ctx, th); err == nil || owner {
		t.Fatalf("ownerTopicErr with a corrupt owner chat = %v, %v, want an error", owner, err)
	}
	if err := d.recoverMediaWork(ctx); err != nil {
		t.Fatalf("recoverMediaWork = %v, want startup to continue", err)
	}
	if body() != retryBody {
		t.Fatal("marker cleared on an owner read error; the paired owner's retry is lost")
	}
	if _, ok, _ := d.st.OutboxIDByKey(ctx, th.ID, "file-retry:9301:0"); ok {
		t.Fatal("file retry notice queued while the owner was unreadable")
	}

	// Nobody paired is a plain not-owner, not an error.
	for _, k := range []string{"owner_user_id", "owner_chat_id"} {
		if err := d.st.Delete(ctx, k); err != nil {
			t.Fatal(err)
		}
	}
	if owner, err := d.ownerTopicErr(ctx, th); err != nil || owner {
		t.Fatalf("ownerTopicErr with nobody paired = %v, %v, want false, nil", owner, err)
	}

	// Readable and paired again: recovery queues the notice and keeps
	// the marker for the retry button.
	setOwner(t, d, 2001, chat)
	if err := d.recoverMediaWork(ctx); err != nil {
		t.Fatalf("recoverMediaWork = %v, want startup to continue", err)
	}
	if _, ok, _ := d.st.OutboxIDByKey(ctx, th.ID, "file-retry:9301:0"); !ok {
		t.Fatal("file retry notice not queued for the paired owner after the read error")
	}
	if body() != retryBody {
		t.Fatal("paired owner's file retry marker cleared; the retry button needs it")
	}
}

// Media replies that do not go through replyTopic (voice failures, file
// too large) and failed-download retry notices queue nothing for a
// previous owner's topic after unpair, and a refused insert leaves the
// work marker for startup recovery to clear. The paired owner's still
// queue, and their markers clear or stay as before.
func TestMediaNoticesAfterUnpairLeaveMarker(t *testing.T) {
	d, _ := cleanupDaemon(t)
	ctx := context.Background()
	d.ctx = ctx
	const oldChat, newChat = 1000, 2000
	setOwner(t, d, 2001, newChat)
	oldTh := cleanupTopic(t, d, oldChat, 81)
	newTh := cleanupTopic(t, d, newChat, 82)
	retryBody, err := encodeFileRetry(fileRetry{FileID: "f1", Name: "a.jpg", Size: 3})
	if err != nil {
		t.Fatal(err)
	}
	seed := func(updateID int64, th store.Thread, kind, body string) {
		if _, err := d.st.InsertInbound(ctx, store.Inbound{
			UpdateID: updateID, ChatID: th.ChatID, MessageThreadID: th.MessageThreadID,
			TGMessageID: updateID + 1, FromID: th.ChatID, ThreadID: th.ID,
			Kind: kind, State: store.InboundDone, Body: body, CreatedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	body := func(updateID int64) string {
		in, ok, err := d.st.InboundByID(ctx, updateID)
		if err != nil || !ok {
			t.Fatalf("inbound %d: %v, %v", updateID, ok, err)
		}
		return in.Body
	}
	queued := func(th store.Thread, key string) bool {
		_, ok, err := d.st.OutboxIDByKey(ctx, th.ID, key)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	seed(9401, oldTh, "voice", voicePendingBody)
	seed(9403, oldTh, "file", retryBody)
	seed(9405, newTh, "voice", voicePendingBody)
	seed(9407, newTh, "file", retryBody)

	// Voice failure and file-too-large replies for the old owner: not
	// queued, markers left for startup recovery.
	if d.mediaWorkNotice(oldTh, 9401, "reply:voice:9401", voiceFailText) {
		t.Error("voice reply queued for the previous owner")
	}
	if queued(oldTh, "reply:voice:9401") || body(9401) != voicePendingBody {
		t.Errorf("refused voice reply: queued=%v marker=%q, want not queued, marker kept", queued(oldTh, "reply:voice:9401"), body(9401))
	}
	if d.mediaWorkNotice(oldTh, 9403, "reply:file-too-large:9403", "too large") {
		t.Error("file-too-large reply queued for the previous owner")
	}
	if queued(oldTh, "reply:file-too-large:9403") || body(9403) != retryBody {
		t.Errorf("refused file-too-large reply: queued=%v marker kept=%v, want not queued, marker kept", queued(oldTh, "reply:file-too-large:9403"), body(9403) == retryBody)
	}
	// The paired owner's queue and clear their markers, as before.
	if !d.mediaWorkNotice(newTh, 9405, "reply:voice:9405", voiceFailText) {
		t.Error("voice reply not queued for the paired owner")
	}
	if !queued(newTh, "reply:voice:9405") || body(9405) != "" {
		t.Errorf("paired voice reply: queued=%v marker=%q, want queued, marker cleared", queued(newTh, "reply:voice:9405"), body(9405))
	}
	if !d.mediaWorkNotice(newTh, 9407, "reply:file-too-large:9407", "too large") {
		t.Error("file-too-large reply not queued for the paired owner")
	}
	if !queued(newTh, "reply:file-too-large:9407") || body(9407) != "" {
		t.Errorf("paired file-too-large reply: queued=%v marker=%q, want queued, marker cleared", queued(newTh, "reply:file-too-large:9407"), body(9407))
	}

	// A download failing after unpair queues no retry notice and leaves
	// the marker; the paired owner's failure still queues one.
	f := fileRetry{FileID: "f1", Name: "a.jpg", Size: 3}
	seed(9411, oldTh, "file", retryBody)
	seed(9413, newTh, "file", retryBody)
	d.fileDownloadFailed(oldTh, 9411, f, errors.New("boom"))
	if queued(oldTh, "file-retry:9411:0") || body(9411) != retryBody {
		t.Errorf("download failing after unpair: queued=%v marker kept=%v, want not queued, marker kept", queued(oldTh, "file-retry:9411:0"), body(9411) == retryBody)
	}
	d.fileDownloadFailed(newTh, 9413, f, errors.New("boom"))
	if !queued(newTh, "file-retry:9413:0") || body(9413) != retryBody {
		t.Errorf("paired download failure: queued=%v marker kept=%v, want both", queued(newTh, "file-retry:9413:0"), body(9413) == retryBody)
	}
	// Too large on the same path is a media reply, not a retry notice.
	seed(9415, oldTh, "file", retryBody)
	d.fileDownloadFailed(oldTh, 9415, f, telegram.ErrTooLarge)
	if queued(oldTh, "reply:file-too-large:9415") || body(9415) != retryBody {
		t.Errorf("too-large download after unpair: queued=%v marker kept=%v, want not queued, marker kept", queued(oldTh, "reply:file-too-large:9415"), body(9415) == retryBody)
	}

	// A retry download finishing after unpair queues no fresh notice,
	// too-large or not; the paired owner's still does.
	seed(9421, oldTh, "file", retryBody)
	d.fileRetryDone(evFileRetryDone{updateID: 9421, callbackUpdateID: 9422, thread: oldTh,
		chatID: oldChat, messageID: 999, file: f, err: errors.New("boom")})
	if queued(oldTh, "file-retry:9421:9422") || body(9421) != retryBody {
		t.Errorf("retry failing after unpair: queued=%v marker kept=%v, want not queued, marker kept", queued(oldTh, "file-retry:9421:9422"), body(9421) == retryBody)
	}
	seed(9425, oldTh, "file", retryBody)
	d.fileRetryDone(evFileRetryDone{updateID: 9425, callbackUpdateID: 9426, thread: oldTh,
		chatID: oldChat, messageID: 998, file: f, err: telegram.ErrTooLarge})
	if queued(oldTh, "reply:file-too-large:9425:9426") || body(9425) != retryBody {
		t.Errorf("retry too large after unpair: queued=%v marker kept=%v, want not queued, marker kept", queued(oldTh, "reply:file-too-large:9425:9426"), body(9425) == retryBody)
	}
	seed(9431, newTh, "file", retryBody)
	d.fileRetryDone(evFileRetryDone{updateID: 9431, callbackUpdateID: 9432, thread: newTh,
		chatID: newChat, messageID: 997, file: f, err: errors.New("boom")})
	if !queued(newTh, "file-retry:9431:9432") {
		t.Error("paired retry failure notice not queued")
	}

	// Startup recovery clears the markers the refused inserts left, and
	// queues nothing for the previous owner.
	if err := d.recoverMediaWork(ctx); err != nil {
		t.Fatalf("recoverMediaWork = %v, want startup to continue", err)
	}
	for _, id := range []int64{9401, 9403, 9411, 9415, 9421, 9425} {
		if body(id) != "" {
			t.Errorf("previous owner's marker %d kept after recovery: %q", id, body(id))
		}
	}
}

// The voice setup prompt goes out directly, not through the outbox, so
// the sweep cannot cancel it: after unpair it must not post to the
// previous owner's chat. The paired owner still gets it.
func TestPromptHexSetupSkipsPreviousOwner(t *testing.T) {
	d, srv := cleanupDaemon(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	d.ctx = ctx
	go func() { _ = d.snd.Run(ctx) }()
	const oldChat, newChat = 1000, 2000
	setOwner(t, d, 2001, newChat)
	oldTh := cleanupTopic(t, d, oldChat, 81)
	newTh := cleanupTopic(t, d, newChat, 82)

	d.promptHexSetup(oldTh)
	d.promptHexSetup(newTh)
	deadline := time.Now().Add(5 * time.Second)
	for len(srv.Messages(newChat)) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(srv.Messages(newChat)) == 0 {
		t.Fatal("paired owner never got the voice setup prompt")
	}
	for _, m := range srv.Messages(oldChat) {
		if m.FromBot {
			t.Fatalf("voice setup prompt went to the previous owner's chat: %+v", m)
		}
	}
}

// The voice setup buttons and their setup worker send directly, not
// through the outbox: after unpair, a previous owner's tap must not
// send the action items or start setup (which runs Mac commands), and
// a setup worker for a previous owner's chat must post nothing. The
// paired owner still gets both.
func TestVoiceSetupSkipsPreviousOwner(t *testing.T) {
	d, srv := cleanupDaemon(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	d.ctx = ctx
	go func() { _ = d.snd.Run(ctx) }()
	const oldChat, newChat = 1000, 2000
	setOwner(t, d, 2001, newChat)
	cleanupTopic(t, d, oldChat, 81)
	cleanupTopic(t, d, newChat, 82)
	d.voiceSetupReady.Store(true)

	cb := func(chat, topic int64) *telegram.CallbackQuery {
		return &telegram.CallbackQuery{
			ID:   "cb",
			From: telegram.User{ID: 1001},
			Message: &telegram.Message{
				MessageID: 7, MessageThreadID: topic,
				Chat: telegram.Chat{ID: chat},
			},
		}
	}
	d.voiceSetupButton(cb(oldChat, 81), "a")
	d.voiceSetupButton(cb(oldChat, 81), "y")
	d.setupHex(oldChat, 81)
	d.voiceSetupButton(cb(newChat, 82), "a")
	d.setupHex(newChat, 82)

	deadline := time.Now().Add(5 * time.Second)
	for len(srv.Messages(newChat)) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(srv.Messages(newChat)) < 2 {
		t.Fatalf("paired owner got %d voice setup messages, want action items and setup progress", len(srv.Messages(newChat)))
	}
	// Give any wrongly spawned old-owner setup worker a chance to post.
	time.Sleep(200 * time.Millisecond)
	for _, m := range srv.Messages(oldChat) {
		if m.FromBot {
			t.Fatalf("voice setup posted to the previous owner's chat: %+v", m)
		}
	}
}

// Mid-setup unpair: the setup worker rechecks the stored owner before
// each edit and state-changing setup command, so a worker whose owner
// is revoked between steps runs no later command and edits nothing.
// Each subtest revokes the owner at a different step (inside the fake
// CLI lookup or command) and pins the gate for the next step.
func TestVoiceSetupRechecksOwnerMidSetup(t *testing.T) {
	const chat, topic = 2000, 82
	all := []string{
		"brew install --cask anomalyco/tap/hex",
		"brew install ffmpeg",
		"hex status --json",
		"hex start",
		"hex labs on transcribe-files",
		"hex model install",
		"hex status --json",
	}
	cases := []struct {
		name string
		// revokeAt names the fake lookup/command during which the
		// stored owner changes; "" never revokes (paired control).
		revokeAt string
		want     []string
	}{
		{"paired owner completes", "", all},
		{"revoked at brew lookup", "lookup brew", nil},
		{"revoked during hex install", all[0], all[:1]},
		{"revoked during ffmpeg install", all[1], all[:3]}, // read-only status poll is not gated; start gate refuses
		{"revoked during status check", all[2], all[:3]},
		{"revoked during hex start", all[3], all[:4]},
		{"revoked during labs enable", all[4], all[:5]},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, srv := cleanupDaemon(t)
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			d.ctx = ctx
			go func() { _ = d.snd.Run(ctx) }()
			setOwner(t, d, 2001, chat)
			cleanupTopic(t, d, chat, topic)
			d.timing.VoiceModelPoll = 10 * time.Millisecond

			dir := t.TempDir()
			fake := func(name string) string {
				p := filepath.Join(dir, name)
				if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
					t.Fatal(err)
				}
				return p
			}
			paths := map[string]string{"brew": fake("brew"), "hex": fake("hex"), "ffmpeg": fake("ffmpeg")}
			installed := map[string]bool{"brew": true}
			revoke := func(at string) {
				if at == tc.revokeAt {
					setOwner(t, d, 9999, 9999)
				}
			}
			d.voiceLookPath = func(name string) (string, error) {
				revoke("lookup " + name)
				if p, ok := paths[name]; ok && installed[name] {
					return p, nil
				}
				return "", errors.New("not found")
			}
			var ran []string
			statusCalls := 0
			d.voiceCommand = func(_ context.Context, exe string, args ...string) ([]byte, error) {
				cmd := filepath.Base(exe) + " " + strings.Join(args, " ")
				ran = append(ran, cmd)
				switch cmd {
				case all[0]:
					installed["hex"] = true
				case all[1]:
					installed["ffmpeg"] = true
				case "hex status --json":
					statusCalls++
					if statusCalls == 1 {
						revoke(cmd)
						return []byte(`{"code":"not-running"}`), errors.New("not running")
					}
					return []byte(`{"code":"running","model":{"installed":true,"preparing":null},"permissions":{"transcription_model":true}}`), nil
				}
				revoke(cmd)
				return nil, nil
			}

			d.setupHex(chat, topic)

			if strings.Join(ran, "\n") != strings.Join(tc.want, "\n") {
				t.Fatalf("setup commands ran %q, want %q", ran, tc.want)
			}
			edits := 0
			for _, m := range srv.Messages(chat) {
				edits += m.Edits
			}
			if tc.revokeAt == "" && edits == 0 {
				t.Fatal("paired owner setup made no progress edits")
			}
			if tc.revokeAt == "lookup brew" && edits != 0 {
				t.Fatalf("setup edited the progress message %d times after revocation, want 0", edits)
			}
		})
	}
}
