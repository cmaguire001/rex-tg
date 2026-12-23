package daemon

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"rex-tg/internal/agents"
	"rex-tg/internal/automation"
	"rex-tg/internal/store"
)

func TestFileReadyAutomationBaselinesAndKeepsRelinkedResultInOriginInbox(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	source := filepath.Join(home, "backup.json")
	if err := os.WriteFile(source, []byte("{\"generation\":\"backup-7\",\"ready\":false}"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "rex-tg.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	origin, err := st.UpsertConversation(ctx, store.Conversation{Runtime: agents.Pi, NativeID: "origin", Transcript: "/tmp/origin.jsonl", CWD: home})
	if err != nil {
		t.Fatal(err)
	}
	th, err := st.LinkTopic(ctx, 123, 77, origin.ID, "origin", now)
	if err != nil {
		t.Fatal(err)
	}
	def := automation.Definition{
		ID: "backup-ready", Owner: 55, Thread: th.ID, Origin: origin.ID, Runtime: string(agents.Pi),
		Name: "Backup report", Action: automation.Pi, Preset: automation.PiTextPreset,
		Text: "Summarize the backup status", WatchPath: source,
		Trigger: automation.Trigger{Kind: automation.Event, Source: "file-ready", Minutes: 5},
		Expires: now.Add(24 * time.Hour),
	}
	if saved, err := st.SaveAutomationDraft(ctx, def); err != nil || !saved {
		t.Fatalf("save draft: %v %v", saved, err)
	}
	if enabled, err := st.EnableAutomation(ctx, def.Owner, def.ID, 1, now); err != nil || !enabled {
		t.Fatalf("enable: %v %v", enabled, err)
	}
	def, err = st.Automation(ctx, def.Owner, def.ID)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"owner_user_id": "55", "owner_chat_id": "123"} {
		if err := st.Set(ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}
	var calls atomic.Int32
	d := &daemon{
		ctx: ctx, st: st, ownerUser: def.Owner, ownerChat: 123, home: home,
		log: slog.New(slog.NewTextHandler(io.Discard, nil)), now: func() time.Time { return now },
		timing:          Timing{AutomationCheck: 20 * time.Millisecond}.withDefaults(),
		automationSlots: make(chan struct{}, 1),
		automationRun: func(_ context.Context, prompt string) (string, error) {
			calls.Add(1)
			return "Ready report for: " + prompt, nil
		},
	}
	d.tickEventAutomation(def, now)
	got, err := st.AutomationInbox(ctx, def.Owner, origin.ID)
	if err != nil || len(got) != 0 || calls.Load() != 0 {
		t.Fatalf("baseline triggered work: %+v calls=%d err=%v", got, calls.Load(), err)
	}
	replacement, err := st.UpsertConversation(ctx, store.Conversation{Runtime: agents.Pi, NativeID: "replacement", Transcript: "/tmp/replacement.jsonl"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.TakeOver(ctx, th.ID, replacement.ID); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, []byte("{\"generation\":\"backup-7\",\"ready\":true}"), 0o600); err != nil {
		t.Fatal(err)
	}
	d.tickEventAutomation(def, now.Add(5*time.Minute))
	d.wg.Wait()
	inbox, err := st.AutomationInbox(ctx, def.Owner, origin.ID)
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || len(inbox) != 1 || inbox[0].State != automation.Succeeded || inbox[0].Result != "Ready report for: Summarize the backup status" {
		t.Fatalf("event run = %+v calls=%d", inbox, calls.Load())
	}
	if _, ok, err := st.OutboxIDByKey(ctx, th.ID, "automation-result:"+inbox[0].ID); err != nil || ok {
		t.Fatalf("relinked topic received a notice: %v %v", ok, err)
	}
	d.tickEventAutomation(def, now.Add(10*time.Minute))
	d.wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("same generation ran %d times", calls.Load())
	}
}
