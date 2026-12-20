package daemon

import (
	"context"
	"sync"
	"testing"

	"rex-tg/internal/agents"
	"rex-tg/internal/store"
)

// Concurrent conditional writers on the same checked value: exactly one
// applies. This is the property the resurrection-race fix rests on when
// unpair, /rekey, login learning, and pairing race across processes.
func TestUpdateKVIfConcurrentOnlyOneApplies(t *testing.T) {
	d := storeDaemon(t)
	ctx := context.Background()
	if err := d.st.Set(ctx, "cond", "live"); err != nil {
		t.Fatal(err)
	}
	const writers = 16
	var wg sync.WaitGroup
	applied := make(chan bool, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := d.st.UpdateKVIf(ctx, "cond", "live",
				map[string]string{"cond": "spent"}, nil)
			if err != nil {
				t.Error(err)
			}
			applied <- ok
		}()
	}
	wg.Wait()
	close(applied)
	n := 0
	for ok := range applied {
		if ok {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d concurrent writers applied, want exactly 1", n)
	}
}

// /rekey racing unpair, either order: the owner and learned logins stay
// deleted and the stored key is never the old daemon's key afterwards.
func TestRekeyRacingUnpairNeverResurrects(t *testing.T) {
	for i := 0; i < 30; i++ {
		d := storeDaemon(t)
		ctx := context.Background()
		if err := d.st.Set(ctx, "owner_user_id", "42"); err != nil {
			t.Fatal(err)
		}
		if err := d.st.Set(ctx, miniLoginsKey, `["phone@example.com"]`); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); d.rekey(ctx) }()
		go func() { defer wg.Done(); _, _ = Unpair(ctx, d.st) }()
		wg.Wait()
		if _, ok, _ := d.st.Get(ctx, "owner_user_id"); ok {
			t.Fatalf("iteration %d: owner resurrected", i)
		}
		if _, ok, _ := d.st.Get(ctx, miniLoginsKey); ok {
			t.Fatalf("iteration %d: mini_logins resurrected", i)
		}
		if v, _, _ := d.st.Get(ctx, kbKeyKV); v == testButtonsKey || len(v) != 64 {
			t.Fatalf("iteration %d: kb_key = %q, want a rotated key", i, v)
		}
	}
}

// Unpair ends queued rows in every topic and of every kind, not only the
// topic or text rows a narrower fix might reach.
func TestUnpairEndsLiveInputAcrossThreadsAndKinds(t *testing.T) {
	d, th, now := deliveryDaemon(t)
	conv, err := d.st.UpsertConversation(d.ctx, store.Conversation{Runtime: agents.Pi, NativeID: "c2", FirstSeenAt: now})
	if err != nil {
		t.Fatal(err)
	}
	th2, err := d.st.LinkTopic(d.ctx, 7, 12, conv.ID, "topic2", now)
	if err != nil {
		t.Fatal(err)
	}
	rows := []store.Inbound{
		{UpdateID: 201, ChatID: 7, MessageThreadID: 11, FromID: 7, Kind: "text", Body: "a", ThreadID: th.ID, State: store.InboundQueued, CreatedAt: now},
		{UpdateID: 202, ChatID: 7, MessageThreadID: 12, FromID: 7, Kind: "control", Body: "b", ThreadID: th2.ID, State: store.InboundQueued, CreatedAt: now},
		{UpdateID: 203, ChatID: 7, MessageThreadID: 11, FromID: 7, Kind: "text", Body: "c", ThreadID: th.ID, State: store.InboundTyping, CreatedAt: now},
	}
	for _, r := range rows {
		if _, err := d.st.InsertInbound(d.ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.st.Set(d.ctx, "owner_user_id", "7"); err != nil {
		t.Fatal(err)
	}
	if _, err := Unpair(d.ctx, d.st); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{201, 202} {
		if got := inboundState(t, d, id); got != store.InboundRefused {
			t.Errorf("row %d: state %q, want refused", id, got)
		}
	}
	// A row mid-typing is live input too: if typing fails before
	// anything is pasted, the retry path would write it back to queued
	// after the sweep, so unpair ends it in the same transaction
	// rather than leaving it to restart recovery.
	if got := inboundState(t, d, 203); got != store.InboundRefused {
		t.Errorf("typing row: state %q, want refused", got)
	}
}

// Every keyboard-carrying part kind is buttonless for a previous owner's
// chat, and carries buttons for the current owner's.
func TestKeyboardPartsSkipOldChatAllKinds(t *testing.T) {
	k := &keyboardSource{}
	k.snap.Store(&kbSnap{key: testButtonsKey, gen: "2", url: "https://mac.example.ts.net/"})
	k.ownerChat.Store(8)
	for _, key := range []string{"intro:4", "attach:4:9", "keyboard:9:2:-", "reply:9:help"} {
		if kb := k.forPart(store.Part{Kind: "notice", Key: key, ThreadID: 4, ChatID: 7}); kb != nil {
			t.Errorf("%s: old owner's chat got a keyboard", key)
		}
		if kb := k.forPart(store.Part{Kind: "notice", Key: key, ThreadID: 4, ChatID: 8}); kb == nil {
			t.Errorf("%s: new owner's chat got no keyboard", key)
		}
	}
}

// A keyboard-version bump (showKeyboard) after a new pairing must not
// post the note into the previous owner's still-open topics either.
func TestShowKeyboardSkipsOldOwnerTopics(t *testing.T) {
	d, oldTh, now := deliveryDaemon(t)
	conv, err := d.st.UpsertConversation(d.ctx, store.Conversation{Runtime: agents.Pi, NativeID: "c2", FirstSeenAt: now})
	if err != nil {
		t.Fatal(err)
	}
	newTh, err := d.st.LinkTopic(d.ctx, 8, 12, conv.ID, "topic", now)
	if err != nil {
		t.Fatal(err)
	}
	d.ownerUser, d.ownerChat = 8, 8
	d.kb.ownerChat.Store(8)
	// Stale marker from the previous owner's era forces the broadcast.
	if err := d.st.Set(d.ctx, keyboardKey, "1:1:-"); err != nil {
		t.Fatal(err)
	}
	d.showKeyboard(d.ctx)
	key := "keyboard:" + d.kb.value()
	if _, ok, err := d.st.OutboxIDByKey(d.ctx, oldTh.ID, key); err != nil || ok {
		t.Errorf("version-bump note queued for old topic: ok %v err %v, want none", ok, err)
	}
	if _, ok, err := d.st.OutboxIDByKey(d.ctx, newTh.ID, key); err != nil || !ok {
		t.Errorf("version-bump note for new topic: ok %v err %v, want queued", ok, err)
	}
}
