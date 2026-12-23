package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"rex-tg/internal/daemon"
	"rex-tg/internal/rex/rextest"
	"rex-tg/internal/store"
	"rex-tg/internal/telegram"
	"rex-tg/internal/telegram/tgtest"
)

func TestVersionAndHelp(t *testing.T) {
	te := newTestEnv(t)
	if code := te.run("version"); code != 0 || strings.TrimSpace(te.stdout.String()) != "rex-tg dev" {
		t.Fatalf("version: %d %q", code, te.stdout)
	}
	if code := te.run("help"); code != 0 || !strings.Contains(te.stdout.String(), "doctor") {
		t.Fatalf("help: %d %q", code, te.stdout)
	}
	if code := te.run("bogus"); code != 2 || te.stderr.Len() == 0 {
		t.Fatalf("bogus: %d %q", code, te.stderr)
	}
}

func TestLoginTokenStdin(t *testing.T) {
	srv := tgtest.New(t)
	te := newTestEnv(t)
	te.TelegramBase = srv.URL()
	te.Stdin = strings.NewReader(srv.Token() + "\n")
	if code := te.run("login", "--token-stdin"); code != 0 {
		t.Fatalf("exit %d: %s", code, te.stderr)
	}
	if te.storedToken() != srv.Token() {
		t.Errorf("stored token = %q", te.storedToken())
	}
	if strings.Contains(te.securityArgv(), srv.Token()) {
		t.Error("token in security argv")
	}
	out := te.stdout.String()
	if !strings.Contains(out, "Bot: @") || !strings.Contains(out, "Threaded Mode: on") || !strings.Contains(out, "Send /start ABC-123 to @") || !strings.Contains(out, "within 10 minutes") {
		t.Errorf("output:\n%s", out)
	}
	if strings.Contains(out, srv.Token()) {
		t.Error("token printed")
	}
}

func TestLoginThreadedModeOff(t *testing.T) {
	srv := tgtest.New(t)
	srv.SetTopicsEnabled(false)
	te := newTestEnv(t)
	te.TelegramBase = srv.URL()
	te.Stdin = strings.NewReader(srv.Token() + "\n")
	if code := te.run("login", "--token-stdin"); code != 0 {
		t.Fatalf("exit %d: %s", code, te.stderr)
	}
	if !strings.Contains(te.stdout.String(), "@BotFather") || !strings.Contains(te.stdout.String(), "OFF") {
		t.Errorf("output:\n%s", te.stdout)
	}
}

func TestLoginRejectsBadToken(t *testing.T) {
	srv := tgtest.New(t)
	te := newTestEnv(t)
	te.TelegramBase = srv.URL()
	te.Stdin = strings.NewReader("123:wrong\n")
	if code := te.run("login", "--token-stdin"); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if te.storedToken() != "" {
		t.Error("bad token stored")
	}
	if strings.Contains(te.stderr.String(), "123:wrong") {
		t.Error("token in error output")
	}
}

func TestLoginInteractive(t *testing.T) {
	srv := tgtest.New(t)
	te := newTestEnv(t)
	te.TelegramBase = srv.URL()
	te.Interactive = realSecurityInteractive(srv.Token() + "\n")
	if code := te.run("login"); code != 0 {
		t.Fatalf("exit %d: %s", code, te.stderr)
	}
	if te.storedToken() != srv.Token() {
		t.Errorf("stored token = %q", te.storedToken())
	}
	if !strings.Contains(te.securityArgv(), "add-generic-password -U -s rex-tg -a bot-token -w") {
		t.Errorf("argv:\n%s", te.securityArgv())
	}
}

func TestPair(t *testing.T) {
	srv := tgtest.New(t)
	te := newTestEnv(t)
	te.TelegramBase = srv.URL()
	if err := te.Env.keychain().Set(context.Background(), "rex-tg", "bot-token", srv.Token()); err != nil {
		t.Fatal(err)
	}
	if code := te.run("pair"); code != 0 {
		t.Fatalf("exit %d: %s", code, te.stderr)
	}
	out := te.stdout.String()
	if !strings.HasPrefix(out, "Send /start ") || !strings.Contains(out, " to @") || !strings.Contains(out, "within 10 minutes.") {
		t.Errorf("output %q", out)
	}
}

func TestPairBotNameFallbacks(t *testing.T) {
	te := newTestEnv(t)
	if code := te.run("pair"); code != 0 {
		t.Fatalf("exit %d: %s", code, te.stderr)
	}
	if !strings.Contains(te.stdout.String(), " to your bot within 10 minutes.") {
		t.Errorf("output %q", te.stdout)
	}
	st, err := store.Open(filepath.Join(te.stateDir(), "rex-tg.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Set(context.Background(), "bot_username", "kvbot"); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if code := te.run("pair"); code != 0 {
		t.Fatal(code)
	}
	if !strings.Contains(te.stdout.String(), " to @kvbot within") {
		t.Errorf("output %q", te.stdout)
	}
}

func TestInstallUninstall(t *testing.T) {
	te := newTestEnv(t)
	if code := te.run("install"); code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, te.stdout, te.stderr)
	}
	out := te.stdout.String()
	for _, w := range []string{"claude", "codex", "pi", "Claude skill", "Codex/Pi skill", "launchd", "trust the new hook entries"} {
		if !strings.Contains(out, w) {
			t.Errorf("missing %q in\n%s", w, out)
		}
	}
	for _, f := range []string{
		".claude/settings.json", ".codex/hooks.json", ".pi/agent/extensions/rex-tg.ts", "Library/LaunchAgents/local.rex-tg.plist",
	} {
		b, err := os.ReadFile(filepath.Join(te.home, f))
		if err != nil {
			t.Errorf("%s: %v", f, err)
			continue
		}
		if !strings.Contains(string(b), te.exe) {
			t.Errorf("%s does not mention %s", f, te.exe)
		}
	}
	for _, f := range []string{".claude/skills/rex-tg/SKILL.md", ".agents/skills/rex-tg/SKILL.md"} {
		b, err := os.ReadFile(filepath.Join(te.home, f))
		if err != nil {
			t.Errorf("%s: %v", f, err)
			continue
		}
		if !strings.Contains(string(b), "name: rex-tg") || !strings.Contains(string(b), "rex-tg:managed-skill") {
			t.Errorf("%s is not the managed rex-tg skill", f)
		}
	}
	joined := strings.Join(te.runner.all(), "\n")
	if !strings.Contains(joined, "launchctl bootstrap gui/501") {
		t.Errorf("launchctl calls:\n%s", joined)
	}

	// Uninstall removes it all.
	if code := te.run("uninstall"); code != 0 {
		t.Fatalf("uninstall exit %d\n%s\n%s", code, te.stdout, te.stderr)
	}
	for _, f := range []string{
		".pi/agent/extensions/rex-tg.ts", ".claude/skills/rex-tg/SKILL.md", ".agents/skills/rex-tg/SKILL.md",
		"Library/LaunchAgents/local.rex-tg.plist",
	} {
		if _, err := os.Stat(filepath.Join(te.home, f)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still exists", f)
		}
	}
	b, _ := os.ReadFile(filepath.Join(te.home, ".claude/settings.json"))
	if strings.Contains(string(b), "rex-tg hook") {
		t.Errorf("claude hooks remain: %s", b)
	}
}

func TestInstallOnlyAndNoLoad(t *testing.T) {
	te := newTestEnv(t)
	if code := te.run("install", "--only", "pi", "--no-load"); code != 0 {
		t.Fatalf("exit %d: %s", code, te.stderr)
	}
	if _, err := os.Stat(filepath.Join(te.home, ".claude/settings.json")); err == nil {
		t.Error("claude settings written with --only pi")
	}
	if _, err := os.Stat(filepath.Join(te.home, ".pi/agent/extensions/rex-tg.ts")); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(te.home, ".agents/skills/rex-tg/SKILL.md")); err != nil {
		t.Error("shared Codex/Pi skill not installed:", err)
	}
	if _, err := os.Stat(filepath.Join(te.home, ".claude/skills/rex-tg/SKILL.md")); err == nil {
		t.Error("Claude skill installed with --only pi")
	}
	if _, err := os.Stat(filepath.Join(te.home, "Library/LaunchAgents/local.rex-tg.plist")); err != nil {
		t.Error("launchd agent not installed with --only")
	}
	for _, c := range te.runner.all() {
		if strings.Contains(c, "bootstrap") {
			t.Errorf("--no-load ran %q", c)
		}
	}
	if strings.Contains(te.stdout.String(), "trust the new hook entries") {
		t.Error("codex trust reminder with --only pi")
	}
	if code := te.run("install", "--only", "vim"); code != 2 {
		t.Errorf("bad --only exit %d", code)
	}
	// --only on uninstall keeps launchd and removes the shared skill when no
	// other Codex/Pi integration remains.
	te.run("uninstall", "--only", "pi")
	if _, err := os.Stat(filepath.Join(te.home, ".agents/skills/rex-tg/SKILL.md")); !errors.Is(err, os.ErrNotExist) {
		t.Error("shared skill remains after its last consumer was uninstalled")
	}
	if _, err := os.Stat(filepath.Join(te.home, "Library/LaunchAgents/local.rex-tg.plist")); err != nil {
		t.Error("uninstall --only removed launchd agent")
	}
}

func TestUninstallOnlyKeepsSharedSkillForOtherRuntime(t *testing.T) {
	te := newTestEnv(t)
	for _, runtime := range []string{"pi", "codex"} {
		if code := te.run("install", "--only", runtime, "--no-load"); code != 0 {
			t.Fatalf("install --only %s: %s", runtime, te.stderr)
		}
	}
	if code := te.run("uninstall", "--only", "pi"); code != 0 {
		t.Fatalf("uninstall --only pi: %s", te.stdout)
	}
	shared := filepath.Join(te.home, ".agents/skills/rex-tg/SKILL.md")
	if _, err := os.Stat(shared); err != nil {
		t.Fatalf("shared skill removed while Codex remains: %v", err)
	}
	if code := te.run("uninstall", "--only", "codex"); code != 0 {
		t.Fatalf("uninstall --only codex: %s", te.stdout)
	}
	if _, err := os.Stat(shared); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("shared skill remains after both integrations are removed: %v", err)
	}
}

func TestUninstallWouldShiftTrust(t *testing.T) {
	te := newTestEnv(t)
	if code := te.run("install", "--only", "codex", "--no-load"); code != 0 {
		t.Fatal(te.stderr.String())
	}
	path := filepath.Join(te.home, ".codex/hooks.json")
	b, _ := os.ReadFile(path)
	// Add a foreign entry after rex-tg's in every event list.
	var doc map[string]any
	if err := jsonUnmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	hooks := doc["hooks"].(map[string]any)
	for ev, v := range hooks {
		list := v.([]any)
		list = append(list, map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "/other/tool"}}})
		hooks[ev] = list
	}
	nb, _ := jsonMarshal(doc)
	if err := os.WriteFile(path, nb, 0o644); err != nil {
		t.Fatal(err)
	}
	if code := te.run("uninstall", "--only", "codex"); code != 1 {
		t.Fatalf("exit %d\n%s", code, te.stdout)
	}
	if !strings.Contains(te.stdout.String(), "NOT removed") || !strings.Contains(te.stdout.String(), "--force") {
		t.Errorf("output:\n%s", te.stdout)
	}
	if _, err := os.Stat(filepath.Join(te.home, ".agents/skills/rex-tg/SKILL.md")); err != nil {
		t.Errorf("shared skill removed while Codex hooks remain: %v", err)
	}
	if code := te.run("uninstall", "--only", "codex", "--force"); code != 0 {
		t.Fatalf("force exit %d\n%s", code, te.stdout)
	}
	if _, err := os.Stat(filepath.Join(te.home, ".agents/skills/rex-tg/SKILL.md")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("shared skill remains after Codex integration was removed: %v", err)
	}
}

func TestStatus(t *testing.T) {
	te := newTestEnv(t)
	ctx := context.Background()
	if code := te.run("status"); code != 1 {
		t.Fatalf("no database: exit %d", code)
	}
	st, err := store.Open(filepath.Join(te.stateDir(), "rex-tg.db"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	conv, err := st.UpsertConversation(ctx, store.Conversation{Runtime: "claude", NativeID: "s1", Transcript: "/t.jsonl", FirstSeenAt: now})
	if err != nil {
		t.Fatal(err)
	}
	th, err := st.LinkTopic(ctx, 1, 10, conv.ID, "my-project", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertInbound(ctx, store.Inbound{UpdateID: 1, ChatID: 1, MessageThreadID: 10, TGMessageID: 5, FromID: 2, Kind: "text", Body: "SECRET-MESSAGE-TEXT", ThreadID: th.ID, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateAlert(ctx, store.Alert{ThreadID: th.ID, Kind: store.AlertPermission, ScreenHash: "h", State: store.AlertOpen, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	hold, err := json.Marshal(telegram.Hold{Method: "editMessageText", Since: now, Until: now.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Set(ctx, "telegram_hold", string(hold)); err != nil {
		t.Fatal(err)
	}
	id, _, err := st.Enqueue(ctx, store.OutboxItem{ThreadID: th.ID, Key: "k", Kind: "final", Parts: []store.PartContent{{Content: "SECRET-OUTBOX-TEXT", Format: store.FormatPlain}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkPartUnknown(ctx, id, 0); err != nil {
		t.Fatal(err)
	}
	st.Close()

	if code := te.run("status"); code != 0 {
		t.Fatalf("exit %d: %s", code, te.stderr)
	}
	out := te.stdout.String()
	for _, w := range []string{"live", "claude", "my-project", "queued=1", "Unknown parts: 1", "Open alerts: 1", "Queued inbound messages: 1", "Telegram sends held until", "rate limit on editMessageText"} {
		if !strings.Contains(out, w) {
			t.Errorf("missing %q in\n%s", w, out)
		}
	}
	if strings.Contains(out, "SECRET") {
		t.Errorf("message text printed:\n%s", out)
	}
}

func TestStatusHidesClosedTopicDetailsUnlessAll(t *testing.T) {
	te := newTestEnv(t)
	ctx := context.Background()
	st, err := store.Open(filepath.Join(te.stateDir(), "rex-tg.db"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	conv, err := st.UpsertConversation(ctx, store.Conversation{Runtime: "pi", NativeID: "s1", Transcript: "/t.jsonl", FirstSeenAt: now})
	if err != nil {
		t.Fatal(err)
	}
	th, err := st.LinkTopic(ctx, 1, 10, conv.ID, "old-task", now)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetThreadStatus(ctx, th.ID, store.ThreadClosed); err != nil {
		t.Fatal(err)
	}
	outboxID, _, err := st.Enqueue(ctx, store.OutboxItem{
		ThreadID: th.ID, Key: "uncertain", Kind: "final",
		Parts: []store.PartContent{{Content: "uncertain", Format: store.FormatPlain}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkPartUnknown(ctx, outboxID, 0); err != nil {
		t.Fatal(err)
	}
	st.Close()

	if code := te.run("status"); code != 0 {
		t.Fatalf("status exit %d: %s", code, te.stderr)
	}
	out := te.stdout.String()
	for _, want := range []string{"Topics: 0 live, 0 offline, 1 closed", "Closed topic details omitted", "use --all", "Unknown parts: 1"} {
		if !strings.Contains(out, want) {
			t.Errorf("default status missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "old-task") {
		t.Errorf("default status printed a closed topic detail:\n%s", out)
	}

	te.stdout.Reset()
	if code := te.run("status", "--all"); code != 0 {
		t.Fatalf("status --all exit %d: %s", code, te.stderr)
	}
	if !strings.Contains(te.stdout.String(), "closed   pi") || !strings.Contains(te.stdout.String(), "old-task") || !strings.Contains(te.stdout.String(), "unknown-parts=1") {
		t.Errorf("status --all omitted closed topic:\n%s", te.stdout)
	}
}

func TestDoctor(t *testing.T) {
	srv := tgtest.New(t)
	fx := rextest.New(t)
	fx.On([]string{"whoami"}, `{"account":"a","rex_version":"1.2","session_count":2}`, 0)
	te := newTestEnv(t)
	te.TelegramBase = srv.URL()
	te.writeConfig("[rex]\ncli = \"" + fx.Bin() + "\"\n")
	ctx := context.Background()

	// Everything missing: failures.
	if code := te.run("doctor"); code != 1 {
		t.Fatalf("empty setup exit %d\n%s", code, te.stdout)
	}
	if !strings.Contains(te.stdout.String(), "✗ bot token") {
		t.Errorf("output:\n%s", te.stdout)
	}

	// Set everything up.
	if err := te.Env.keychain().Set(ctx, "rex-tg", "bot-token", srv.Token()); err != nil {
		t.Fatal(err)
	}
	if code := te.run("install"); code != 0 {
		t.Fatalf("install: %s", te.stdout)
	}
	st, err := store.Open(filepath.Join(te.stateDir(), "rex-tg.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Set(ctx, "owner_user_id", "42"); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if code := te.run("doctor"); !strings.Contains(te.stdout.String(), "✓ transcript formats: no unknown line types") {
		t.Fatalf("exit %d\n%s", code, te.stdout)
	}
	st, _ = store.Open(filepath.Join(te.stateDir(), "rex-tg.db"))
	_ = st.Set(ctx, "unknown_line_types", `{"claude":{"foo":12,"bar":1}}`)
	st.Close()
	te.run("doctor")
	if !strings.Contains(te.stdout.String(), "! claude: 2 unknown line types (foo ×12, bar ×1)") {
		t.Fatalf("unknown types line missing:\n%s", te.stdout)
	}
	st, _ = store.Open(filepath.Join(te.stateDir(), "rex-tg.db"))
	_ = st.Delete(ctx, "unknown_line_types")
	st.Close()
	if err := os.MkdirAll(filepath.Join(te.stateDir(), "spool"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(te.stateDir(), 0o700); err != nil {
		t.Fatal(err)
	}

	// The command menu: an older list for all private chats hides the
	// default list until the daemon sets one for the owner's chat.
	st, _ = store.Open(filepath.Join(te.stateDir(), "rex-tg.db"))
	_ = st.Set(ctx, "owner_chat_id", "42")
	st.Close()
	srv.SetCommandsFor(telegram.BotCommandScope{Type: "all_private_chats"}, []telegram.BotCommand{{Command: "sessions", Description: "old"}})
	te.run("doctor")
	if !strings.Contains(te.stdout.String(), "! command menu shows 1 other commands (list for all private chats: /sessions)") {
		t.Fatalf("menu line missing:\n%s", te.stdout)
	}
	srv.SetCommandsFor(telegram.BotCommandScope{Type: "chat", ChatID: 42}, daemon.BotCommands())

	if code := te.run("doctor"); code != 0 {
		t.Fatalf("exit %d\n%s", code, te.stdout)
	}
	out := te.stdout.String()
	for _, w := range []string{"✓ command menu has the", "✓ Rex CLI works", "✓ bot token", "Threaded Mode is on", "✓ owner is paired", "✓ Claude hooks installed", "✓ Codex hooks installed", "✓ pi extension is current", "✓ Claude skill is current", "✓ Codex/Pi skill is current", "✓ launchd agent local.rex-tg is loaded", "✓ database opens", "mode 0700", "! no daemon is running"} {
		if !strings.Contains(out, w) {
			t.Errorf("missing %q in\n%s", w, out)
		}
	}
	if strings.Contains(out, "✗") {
		t.Errorf("unexpected failure:\n%s", out)
	}

	// Failures: launchd not loaded, bad folder mode, topics off.
	te.runner.fail = func(c string) bool { return strings.HasPrefix(c, "launchctl print") }
	if err := os.Chmod(filepath.Join(te.stateDir(), "spool"), 0o755); err != nil {
		t.Fatal(err)
	}
	srv.SetTopicsEnabled(false)
	if code := te.run("doctor"); code != 1 {
		t.Fatalf("exit %d", code)
	}
	out = te.stdout.String()
	for _, w := range []string{"✗ launchd agent", "✗ folder", "✗ @", "print gui/501/local.rex-tg"} {
		if w == "print gui/501/local.rex-tg" {
			if !strings.Contains(strings.Join(te.runner.all(), "\n"), w) {
				t.Errorf("launchctl call missing")
			}
			continue
		}
		if !strings.Contains(out, w) {
			t.Errorf("missing %q in\n%s", w, out)
		}
	}
}

func TestDoctorDetectsRunningDaemon(t *testing.T) {
	te := newTestEnv(t)
	te.writeConfig("")
	if err := os.MkdirAll(te.stateDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(te.stateDir(), "rex-tg.lock")
	held, err := lockHeld(lock)
	if err != nil || held {
		t.Fatalf("absent lock: %v %v", held, err)
	}
	f, err := os.Create(lock)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if held, err := lockHeld(lock); err != nil || held {
		t.Fatalf("free lock: %v %v", held, err)
	}
	if err := flockForTest(f); err != nil {
		t.Fatal(err)
	}
	if held, err := lockHeld(lock); err != nil || !held {
		t.Fatalf("held lock: %v %v", held, err)
	}
}

func TestDaemonExitCodes(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"already running", daemon.ErrAlreadyRunning, 3},
		{"wrapped already running", errors.Join(errors.New("x"), daemon.ErrAlreadyRunning), 3},
		{"failure", errors.New("boom"), 1},
		{"clean", nil, 0},
		{"updated", daemon.ErrUpdated, 75}, // launchd starts the new binary
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			te := newTestEnv(t)
			if err := te.Env.keychain().Set(context.Background(), "rex-tg", "bot-token", "123:tok"); err != nil {
				t.Fatal(err)
			}
			var got daemon.Options
			te.RunDaemon = func(_ context.Context, opt daemon.Options) error {
				got = opt
				return tc.err
			}
			if code := te.run("daemon", "--log-stderr"); code != tc.want {
				t.Fatalf("exit %d, want %d\n%s", code, tc.want, te.stderr)
			}
			if got.Token != "123:tok" || got.Home != te.home || got.Logger == nil {
				t.Errorf("options = %+v", got)
			}
			if _, err := os.Stat(filepath.Join(te.stateDir(), "logs", "rex-tg.log")); err != nil {
				t.Errorf("log file: %v", err)
			}
			if strings.Contains(te.stderr.String(), "123:tok") {
				t.Error("token logged")
			}
		})
	}
}

func TestDaemonWithoutToken(t *testing.T) {
	te := newTestEnv(t)
	te.RunDaemon = func(context.Context, daemon.Options) error {
		t.Error("daemon started without a token")
		return nil
	}
	if code := te.run("daemon"); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(te.stderr.String(), "rex-tg login") {
		t.Errorf("stderr: %q", te.stderr)
	}
}

// The restart after an update is on only under launchd, which starts the
// daemon again.
func TestDaemonWatchesItsBinaryOnlyUnderLaunchd(t *testing.T) {
	for _, tc := range []struct {
		service string
		watch   bool
	}{{"local.rex-tg", true}, {"", false}, {"com.example.terminal", false}} {
		te := newTestEnv(t)
		if err := te.Env.keychain().Set(context.Background(), "rex-tg", "bot-token", "123:tok"); err != nil {
			t.Fatal(err)
		}
		te.Env.Getenv = func(k string) string {
			if k == "XPC_SERVICE_NAME" {
				return tc.service
			}
			return ""
		}
		var got daemon.Options
		te.RunDaemon = func(_ context.Context, opt daemon.Options) error { got = opt; return nil }
		if code := te.run("daemon", "--log-stderr"); code != 0 {
			t.Fatalf("exit %d", code)
		}
		if (got.SelfPath != "") != tc.watch {
			t.Errorf("XPC_SERVICE_NAME=%q: SelfPath = %q, want watching %v", tc.service, got.SelfPath, tc.watch)
		}
	}
}

func TestSameBinary(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "rex-tg")
	other := filepath.Join(dir, "other")
	link := filepath.Join(dir, "link")
	for _, f := range []string{bin, other} {
		if err := os.WriteFile(f, []byte(f), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(bin, link); err != nil {
		t.Fatal(err)
	}
	if !sameBinary(link, bin) {
		t.Error("a link to the binary counts as another copy")
	}
	if sameBinary(other, bin) || sameBinary(filepath.Join(dir, "none"), bin) {
		t.Error("another file counts as the same binary")
	}
}

func seedOwner(t *testing.T, te *testEnv) {
	t.Helper()
	st, err := store.Open(filepath.Join(te.stateDir(), "rex-tg.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for k, v := range map[string]string{
		"owner_user_id": "7", "owner_chat_id": "7", "mini_logins": `["you@example.com"]`,
	} {
		if err := st.Set(context.Background(), k, v); err != nil {
			t.Fatal(err)
		}
	}
}

func ownerStored(t *testing.T, te *testEnv) bool {
	t.Helper()
	st, err := store.Open(filepath.Join(te.stateDir(), "rex-tg.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_, ok, _ := st.Get(context.Background(), "owner_user_id")
	return ok
}

// `rex-tg unpair --yes` revokes the owner and restarts the launchd daemon,
// which keeps the old owner in memory until it restarts.
func TestUnpair(t *testing.T) {
	te := newTestEnv(t)
	seedOwner(t, te)
	if code := te.run("unpair", "--yes"); code != 0 {
		t.Fatalf("exit %d: %s", code, te.stderr)
	}
	if ownerStored(t, te) {
		t.Error("owner_user_id is still stored after unpair")
	}
	out := te.stdout.String()
	if !strings.Contains(out, "Unpaired.") || !strings.Contains(out, "Restarted the daemon") {
		t.Errorf("output %q", out)
	}
	if calls := strings.Join(te.runner.all(), "\n"); !strings.Contains(calls, "launchctl kickstart -k gui/501/local.rex-tg") {
		t.Errorf("launchctl calls:\n%s", calls)
	}
}

// Without --yes, anything but typing "unpair" leaves the owner in place.
func TestUnpairNeedsConfirmation(t *testing.T) {
	te := newTestEnv(t)
	seedOwner(t, te)
	te.Stdin = strings.NewReader("yes\n")
	if code := te.run("unpair"); code == 0 {
		t.Fatalf("exit 0, output %q", te.stdout)
	}
	if !ownerStored(t, te) {
		t.Error("owner was revoked without the confirmation word")
	}
	te.Stdin = strings.NewReader("unpair\n")
	if code := te.run("unpair"); code != 0 {
		t.Fatalf("exit %d: %s", code, te.stderr)
	}
	if ownerStored(t, te) {
		t.Error("owner_user_id is still stored after confirmed unpair")
	}
}

// Unpairing with nobody paired is a clear no-op; without a launchd job the
// restart cannot be confirmed, so it warns on stderr and exits non-zero
// instead of claiming success while a daemon may keep an old owner.
func TestUnpairWhenNotPaired(t *testing.T) {
	te := newTestEnv(t)
	st, err := store.Open(filepath.Join(te.stateDir(), "rex-tg.db"))
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	te.runner.fail = func(string) bool { return true }
	if code := te.run("unpair", "--yes"); code == 0 {
		t.Fatalf("exit 0, output %q", te.stdout)
	}
	if out := te.stdout.String(); !strings.Contains(out, "No owner was paired") {
		t.Errorf("output %q", out)
	}
	if errOut := te.stderr.String(); !strings.Contains(errOut, "NOT YET IN EFFECT") ||
		!strings.Contains(errOut, "Restart the daemon now") {
		t.Errorf("stderr %q", errOut)
	}
}

// If the daemon restart cannot be confirmed, unpair must not report
// success: the running daemon keeps the old owner in memory with full
// control until it restarts, so the command exits non-zero and says the
// revocation is not yet in effect. The stored revocation still happens.
func TestUnpairRestartFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func(string) bool
	}{
		{"no launchd job", func(c string) bool { return strings.HasPrefix(c, "launchctl print") }},
		{"kickstart fails", func(c string) bool { return strings.HasPrefix(c, "launchctl kickstart") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			te := newTestEnv(t)
			seedOwner(t, te)
			te.runner.fail = tc.fail
			if code := te.run("unpair", "--yes"); code == 0 {
				t.Fatalf("exit 0, output %q", te.stdout)
			}
			if ownerStored(t, te) {
				t.Error("owner_user_id is still stored after unpair")
			}
			out := te.stdout.String()
			if strings.Contains(out, "can no longer control") || strings.Contains(out, "takes effect now") {
				t.Errorf("claimed success without a confirmed restart: %q", out)
			}
			errOut := te.stderr.String()
			if !strings.Contains(errOut, "NOT YET IN EFFECT") ||
				!strings.Contains(errOut, "Restart the daemon now") ||
				!strings.Contains(errOut, "foreground") {
				t.Errorf("stderr %q", errOut)
			}
		})
	}
}

// With no database yet, unpair still tries to restart the daemon: one may
// be running against a deleted or moved state directory, holding the old
// owner in memory. Only a confirmed restart is a success.
func TestUnpairMissingDatabase(t *testing.T) {
	te := newTestEnv(t)
	if code := te.run("unpair", "--yes"); code != 0 {
		t.Fatalf("exit %d: %s", code, te.stderr)
	}
	if calls := strings.Join(te.runner.all(), "\n"); !strings.Contains(calls, "launchctl kickstart -k gui/501/local.rex-tg") {
		t.Errorf("launchctl calls:\n%s", calls)
	}
	if out := te.stdout.String(); !strings.Contains(out, "No owner is paired (no database yet)") {
		t.Errorf("output %q", out)
	}

	te = newTestEnv(t)
	te.runner.fail = func(string) bool { return true }
	if code := te.run("unpair", "--yes"); code == 0 {
		t.Fatalf("exit 0, output %q", te.stdout)
	}
	if out := te.stdout.String(); strings.Contains(out, "Run `rex-tg pair`") {
		t.Errorf("claimed full success without a confirmed restart: %q", out)
	}
	if errOut := te.stderr.String(); !strings.Contains(errOut, "NOT YET IN EFFECT") {
		t.Errorf("stderr %q", errOut)
	}
}

// With --config, unpair revokes in that config's database but must not
// restart (or claim to have restarted) the default launchd job, which
// runs a different config: it warns and exits non-zero instead.
func TestUnpairCustomConfig(t *testing.T) {
	te := newTestEnv(t)
	seedOwner(t, te)
	other := filepath.Join(te.home, "other.toml")
	if err := os.WriteFile(other, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if code := te.run("unpair", "--yes", "--config", other); code == 0 {
		t.Fatalf("exit 0, output %q", te.stdout)
	}
	if ownerStored(t, te) {
		t.Error("owner_user_id is still stored after unpair")
	}
	if calls := strings.Join(te.runner.all(), "\n"); strings.Contains(calls, "launchctl") {
		t.Errorf("restarted the default launchd job for a custom config:\n%s", calls)
	}
	if errOut := te.stderr.String(); !strings.Contains(errOut, "NOT YET IN EFFECT") ||
		!strings.Contains(errOut, "--config") {
		t.Errorf("stderr %q", errOut)
	}
}

// Spelling out the default config path with --config is not a custom
// config: the launchd job runs that same file, so unpair restarts it and
// reports success instead of warning.
func TestUnpairExplicitDefaultConfig(t *testing.T) {
	te := newTestEnv(t)
	seedOwner(t, te)
	spelled := te.home + "/.config/other/../rex-tg/./config.toml"
	if code := te.run("unpair", "--yes", "--config", spelled); code != 0 {
		t.Fatalf("exit %d: %s", code, te.stderr)
	}
	if ownerStored(t, te) {
		t.Error("owner_user_id is still stored after unpair")
	}
	if calls := strings.Join(te.runner.all(), "\n"); !strings.Contains(calls, "launchctl kickstart -k gui/501/local.rex-tg") {
		t.Errorf("launchctl calls:\n%s", calls)
	}
}
