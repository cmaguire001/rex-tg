package daemon

import (
	"strings"
	"testing"
	"time"

	"rex-tg/internal/agents"
	"rex-tg/internal/automation"
	"rex-tg/internal/miniapp"
	"rex-tg/internal/store"
)

// Startup caches the owner, then recovery and Telegram calls run before
// the keyboard is loaded and shown. If unpair commits in between, it
// deletes the keyboard marker and rotates the key; the startup must not
// then combine the cached old chat with the rotated key.
func TestStartupKeyboardAfterConcurrentUnpair(t *testing.T) {
	d, th, _ := deliveryDaemon(t)
	d.ownerUser, d.ownerChat = 7, 7
	d.kb.ownerChat.Store(7)
	for k, v := range map[string]string{"owner_user_id": "7", "owner_chat_id": "7", ownerEpochKV: "0"} {
		if err := d.st.Set(d.ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}
	// The barrier: unpair commits after the owner was cached, before
	// initKeyboard/showKeyboard.
	if _, err := Unpair(d.ctx, d.st); err != nil {
		t.Fatal(err)
	}
	rotated, ok, err := d.st.Get(d.ctx, kbKeyKV)
	if err != nil || !ok || rotated == testButtonsKey {
		t.Fatalf("rotated key = %q ok %v err %v", rotated, ok, err)
	}
	d.initKeyboard(d.ctx)
	d.showKeyboard(d.ctx)
	if d.ownerUser != 0 || d.ownerChat != 0 || d.kb.ownerChat.Load() != 0 {
		t.Errorf("owner after startup = %d/%d kb %d, want cleared", d.ownerUser, d.ownerChat, d.kb.ownerChat.Load())
	}
	key := "keyboard:" + d.kb.value()
	if _, ok, err := d.st.OutboxIDByKey(d.ctx, th.ID, key); err != nil || ok {
		t.Errorf("keyboard note queued for the revoked chat: ok %v err %v, want none", ok, err)
	}
	if kb := d.kb.forPart(store.Part{Kind: "notice", Key: key, ThreadID: th.ID, ChatID: 7}); kb != nil {
		t.Error("revoked chat can still receive a keyboard part")
	}
}

// Negative control: with no concurrent unpair, startup still shows the
// keyboard to the paired owner.
func TestStartupKeyboardForPairedOwner(t *testing.T) {
	d, th, _ := deliveryDaemon(t)
	d.ownerUser, d.ownerChat = 7, 7
	d.kb.ownerChat.Store(7)
	for k, v := range map[string]string{"owner_user_id": "7", "owner_chat_id": "7", ownerEpochKV: "0"} {
		if err := d.st.Set(d.ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}
	d.initKeyboard(d.ctx)
	d.showKeyboard(d.ctx)
	if d.ownerChat != 7 || d.kb.ownerChat.Load() != 7 {
		t.Errorf("owner chat = %d kb %d, want 7", d.ownerChat, d.kb.ownerChat.Load())
	}
	key := "keyboard:" + d.kb.value()
	if _, ok, err := d.st.OutboxIDByKey(d.ctx, th.ID, key); err != nil || !ok {
		t.Errorf("keyboard note for the owner: ok %v err %v, want queued", ok, err)
	}
}

// Making a first keyboard key must not overwrite a concurrent unpair
// rotation: the snapshot saw no key, unpair then rotated one in, and the
// conditional init must keep the rotated key and the cleared owner.
func TestStartupMissingKeyInitDoesNotOverwriteRotation(t *testing.T) {
	d, _, _ := deliveryDaemon(t)
	d.ownerUser, d.ownerChat = 7, 7
	d.kb.ownerChat.Store(7)
	for k, v := range map[string]string{"owner_user_id": "7", "owner_chat_id": "7", ownerEpochKV: "0"} {
		if err := d.st.Set(d.ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.st.Delete(d.ctx, kbKeyKV); err != nil {
		t.Fatal(err)
	}
	if err := d.st.Delete(d.ctx, kbGenKV); err != nil {
		t.Fatal(err)
	}
	snap, err := d.ownerKeyboardSnapshot(d.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap.keyOK {
		t.Fatal("snapshot saw a key, want missing")
	}
	if _, err := Unpair(d.ctx, d.st); err != nil {
		t.Fatal(err)
	}
	rotated, _, _ := d.st.Get(d.ctx, kbKeyKV)
	d.applyKeyboardSnapshot(d.ctx, snap)
	if got, _, _ := d.st.Get(d.ctx, kbKeyKV); got != rotated {
		t.Errorf("stored kb_key = %q, want the rotated key %q", got, rotated)
	}
	if d.ownerChat != 0 || d.kb.ownerChat.Load() != 0 {
		t.Errorf("owner chat = %d kb %d, want cleared", d.ownerChat, d.kb.ownerChat.Load())
	}
	if s := d.kb.snap.Load(); s == nil || s.key != rotated {
		t.Errorf("keyboard snapshot = %+v, want the rotated key", s)
	}
}

// round3Topics pairs owner B (8) after A (7): A's topic stays open, B has
// a topic of their own.
func round3Topics(t *testing.T) (d *daemon, oldTh, newTh store.Thread, oldConv, newConv store.Conversation) {
	t.Helper()
	d, oldTh, now := deliveryDaemon(t)
	oldConv, err := d.st.Conversation(d.ctx, oldTh.CurrentConversationID)
	if err != nil {
		t.Fatal(err)
	}
	newConv, err = d.st.UpsertConversation(d.ctx, store.Conversation{Runtime: agents.Pi, NativeID: "c2", FirstSeenAt: now})
	if err != nil {
		t.Fatal(err)
	}
	newTh, err = d.st.LinkTopic(d.ctx, 8, 12, newConv.ID, "new topic", now)
	if err != nil {
		t.Fatal(err)
	}
	d.ownerUser, d.ownerChat = 8, 8
	d.kb.ownerChat.Store(8)
	for k, v := range map[string]string{"owner_user_id": "8", "owner_chat_id": "8", ownerEpochKV: "0"} {
		if err := d.st.Set(d.ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}
	d.miniUp.Store(true)
	return d, oldTh, newTh, oldConv, newConv
}

// The destination picker must not offer the revoked owner's topics to the
// new owner.
func TestPickTopicFiltersRevokedChat(t *testing.T) {
	d, oldTh, newTh, _, _ := round3Topics(t)
	res := d.pickTopic(d.ctx)
	for _, p := range res.Pick {
		if p.Thread == oldTh.ID {
			t.Errorf("picker offered the revoked chat's topic %d", oldTh.ID)
		}
	}
	found := false
	for _, p := range res.Pick {
		if p.Thread == newTh.ID {
			found = true
		}
	}
	if !found {
		t.Errorf("picker = %+v, want the new owner's topic %d", res.Pick, newTh.ID)
	}
}

// Direct thread-id submission must not open a page for the revoked
// chat's topic, for any topic view.
func TestLaunchRejectsRevokedChatTopic(t *testing.T) {
	d, oldTh, newTh, oldConv, _ := round3Topics(t)
	for _, view := range []string{miniapp.ViewTemplates, miniapp.ViewAnnotate, miniapp.ViewScreen, miniapp.ViewConfig} {
		if res := d.Launch(d.ctx, view, oldTh.ID); res.Page != "" {
			t.Errorf("Launch(%s, revoked topic) opened page %q", view, res.Page)
		}
	}
	if res, err := d.LaunchAnnotateExact(d.ctx, oldTh.ID, oldConv.ID); err == nil && res.Page != "" {
		t.Errorf("LaunchAnnotateExact(revoked topic) opened page %q", res.Page)
	}
	if res := d.Launch(d.ctx, miniapp.ViewTemplates, newTh.ID); res.Page == "" {
		t.Errorf("Launch(templates, own topic) = %+v, want a page", res)
	}
	if _, err := d.SaveDraft(d.ctx, oldTh.ID, oldConv.ID, "notes"); err == nil {
		t.Error("SaveDraft accepted the revoked chat's topic")
	}
}

// Notes and templates submitted for the revoked chat's topic must queue
// no input and enqueue no copy to that chat; the new owner's own topic
// still works.
func TestNotesAndTemplateRejectRevokedChatTopic(t *testing.T) {
	d, oldTh, newTh, oldConv, newConv := round3Topics(t)
	c := &controlPanel{d: d}
	act := strings.Repeat("ab", 16)
	if res := c.notes(miniapp.ControlAction{Thread: oldTh.ID, Conv: oldConv.ID, Act: act, Text: "secret notes"}); res.OK {
		t.Errorf("notes to revoked topic = %+v, want refusal", res)
	}
	if res := c.templateMessage(miniapp.ControlAction{Thread: oldTh.ID, Conv: oldConv.ID, Act: act, Text: "secret template"}); res.OK {
		t.Errorf("template to revoked topic = %+v, want refusal", res)
	}
	if qs, err := d.st.QueuedInbound(d.ctx, oldTh.ID); err != nil || len(qs) != 0 {
		t.Errorf("queued input for revoked topic = %v err %v, want none", qs, err)
	}
	for _, key := range []string{"annot:" + act, "template:" + act} {
		if _, ok, err := d.st.OutboxIDByKey(d.ctx, oldTh.ID, key); err != nil || ok {
			t.Errorf("copy %q queued for revoked chat: ok %v err %v, want none", key, ok, err)
		}
	}
	// The central producer refuses cross-chat destinations too.
	if d.queueText(oldTh.ID, 987654, 0, "direct", "text", 0) {
		t.Error("queueText accepted the revoked chat's topic")
	}
	// Negative controls: the new owner's own topic accepts both.
	if res := c.notes(miniapp.ControlAction{Thread: newTh.ID, Conv: newConv.ID, Act: act, Text: "my notes"}); !res.OK {
		t.Errorf("notes to own topic = %+v, want OK", res)
	}
	if res := c.templateMessage(miniapp.ControlAction{Thread: newTh.ID, Conv: newConv.ID, Act: strings.Repeat("cd", 16), Text: "my template"}); !res.OK {
		t.Errorf("template to own topic = %+v, want OK", res)
	}
	if qs, err := d.st.QueuedInbound(d.ctx, newTh.ID); err != nil || len(qs) != 2 {
		t.Errorf("queued input for own topic = %d err %v, want 2", len(qs), err)
	}
}

// An automation's result posts to its topic, so a new automation must not
// target the revoked chat's topic either.
func TestAutomationSaveRejectsRevokedChatTopic(t *testing.T) {
	d, oldTh, newTh, oldConv, newConv := round3Topics(t)
	c := &controlPanel{d: d}
	def := func(id string, th store.Thread, conv store.Conversation) *automation.Definition {
		return &automation.Definition{
			ID: id, Thread: th.ID, Origin: conv.ID, Runtime: string(agents.Pi),
			Name: "reminder", Action: automation.Reminder, Text: "secret reminder",
			Trigger: automation.Trigger{Kind: automation.Once, At: d.now().Add(time.Hour)},
		}
	}
	if res := c.automationAction(miniapp.ControlAction{Op: miniapp.OpAutomationSave, Automation: def("auto-old", oldTh, oldConv)}); res.OK {
		t.Errorf("automation for revoked topic = %+v, want refusal", res)
	}
	if res := c.automationAction(miniapp.ControlAction{Op: miniapp.OpAutomationSave, Automation: def("auto-new", newTh, newConv)}); !res.OK {
		t.Errorf("automation for own topic = %+v, want OK", res)
	}
}
