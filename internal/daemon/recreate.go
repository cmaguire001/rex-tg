package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"rex-tg/internal/agents"
	"rex-tg/internal/agents/claude"
	"rex-tg/internal/agents/codex"
	"rex-tg/internal/agents/pi"
	"rex-tg/internal/registry"
	"rex-tg/internal/rex"
	"rex-tg/internal/store"
)

const recreateOperationPrefix = "recreate_operation:"

const (
	recreateExitSent     = "exit_sent"
	recreateExitObserved = "exit_observed"
	recreateLaunchIssued = "launch_issued"
	recreateComplete     = "complete"
)

type recreateOperation struct {
	Version             int            `json:"version"`
	Phase               string         `json:"phase"`
	ThreadID            int64          `json:"thread_id"`
	ChatID              int64          `json:"chat_id"`
	MessageThreadID     int64          `json:"message_thread_id"`
	ConversationID      int64          `json:"conversation_id"`
	PaneID              int64          `json:"pane_id"`
	Host                string         `json:"host"`
	Session             string         `json:"session"`
	Block               string         `json:"block"`
	PID                 int            `json:"pid"`
	ProcessName         string         `json:"process_name"`
	Runtime             agents.Runtime `json:"runtime"`
	NativeID            string         `json:"native_id"`
	Transcript          string         `json:"transcript"`
	CWD                 string         `json:"cwd"`
	LauncherFingerprint string         `json:"launcher_fingerprint"`
	CreatedAt           time.Time      `json:"created_at"`
	ExpiresAt           time.Time      `json:"expires_at"`
	NewWindow           string         `json:"new_window,omitempty"`
	NewBlock            string         `json:"new_block,omitempty"`
}

func recreateOperationKey(threadID int64) string {
	return fmt.Sprintf("%s%d", recreateOperationPrefix, threadID)
}

func (d *daemon) recreateCommand(th store.Thread, updateID int64, args string) {
	reply := func(text string) {
		d.replyTopic(th, fmt.Sprintf("%d:recreate", updateID), text)
	}
	if strings.TrimSpace(args) != "" {
		reply("Usage: /recreate")
		return
	}
	if d.recreating[th.ID] || d.busy[th.ID] || d.delivering[th.ID] != nil {
		reply("⛔ /recreate needs an idle topic with no message being delivered.")
		return
	}
	if op, ok, err := d.loadRecreateOperation(th.ID); err != nil {
		d.log.Warn("recreate: read operation", "thread", th.ID, "err", err)
		reply("⛔ An earlier /recreate has an unresolved outcome. Inspect the Rex pane and /agents before trying again.")
		return
	} else if ok && op.Phase == recreateComplete {
		if err := d.completeRecreateOperation(op); err != nil {
			d.log.Warn("recreate: remove completed operation", "thread", th.ID, "err", err)
			reply("⛔ The previous /recreate record could not be cleared. Inspect the Rex pane and /agents before trying again.")
			return
		}
	} else if ok {
		reply("⛔ An earlier /recreate has an unresolved outcome. Inspect the Rex pane and /agents before trying again.")
		return
	}
	d.recreating[th.ID] = true
	d.busy[th.ID] = true // hold queued deliveries until this operation ends
	d.spawn(func() {
		defer d.emit(evRecreateDone{threadID: th.ID})
		d.runRecreate(th, updateID)
	})
}

func (d *daemon) runRecreate(th store.Thread, updateID int64) {
	reply := func(text string) {
		d.replyTopic(th, fmt.Sprintf("%d:recreate", updateID), text)
	}
	fail := func(text string) { reply("⛔ " + text) }
	ctx := d.ctx
	unlock := d.lockTopic(th.ID)
	defer unlock()

	if d.paused.Load() {
		fail("Typing is paused. Use /unpause before /recreate.")
		return
	}
	binding, ok := d.topicBinding(th.ID, th.CurrentConversationID)
	runtime, supported := recreateRuntimeFor(binding.conv.Runtime)
	if !supported {
		fail("This needs a live, hook-verified managed Pi, Claude Code, or Codex session in an idle pane.")
		return
	}
	name := runtime.name
	paneReady := binding.pane.State == "idle"
	if binding.conv.Runtime == agents.Claude {
		paneReady = claudeRecreateReadyState(binding.pane.State)
	} else if binding.conv.Runtime == agents.Codex {
		paneReady = codexRecreateReadyState(binding.pane.State)
	}
	if !ok || binding.thread.Status != store.ThreadLive || binding.thread.ChatID != d.ownerChat ||
		binding.conv.NativeID == "" || binding.conv.Transcript == "" ||
		binding.conv.CWD == "" || !filepath.IsAbs(binding.conv.Transcript) || !filepath.IsAbs(binding.conv.CWD) ||
		!binding.hasPane || !binding.pane.GoneAt.IsZero() || binding.pane.PID <= 0 || binding.pane.Host == "" ||
		binding.pane.Session == "" || binding.pane.Block == "" || binding.pane.ProcessName == "" ||
		binding.pane.Source != store.SourceHook || !paneReady {
		fail("This needs a live, hook-verified " + name + " session in an idle pane.")
		return
	}
	queued, err := d.st.QueuedInbound(ctx, th.ID)
	if err != nil || len(queued) != 0 {
		fail("This needs an empty message queue and no in-flight delivery.")
		return
	}
	alerts, err := d.st.OpenAlerts(ctx, th.ID)
	if err != nil || len(alerts) != 0 {
		fail("This needs an idle " + name + " with no open prompt.")
		return
	}
	ready, _, err := d.reg.Ready(ctx, binding.pane.ID, d.now())
	if err != nil || !ready {
		fail("This " + name + " has not reported a safely idle state.")
		return
	}
	if err := verifyRecreateTranscript(binding.conv, runtime.adapter); err != nil {
		fail("The saved " + name + " session and transcript could not be verified.")
		return
	}
	launch := append([]string(nil), d.cfg.Input(binding.conv.Runtime).Launch...)
	if len(launch) == 0 || launch[0] == "" {
		fail("The configured " + name + " launch command is empty.")
		return
	}
	version, fingerprint := 1, launcherFingerprint(launch)
	if binding.conv.Runtime == agents.Claude {
		managed, err := d.managedClaudeProcessLaunch(binding.pane.ProcessName)
		if err != nil || !managed.MatchesTranscript(binding.conv.CWD, binding.conv.NativeID, binding.conv.Transcript) {
			if binding.pane.ProcessName == "cux" {
				fail("cux /recreate needs a managed-cux launch and the exact transcript in its pinned profile. Nothing was sent.")
			} else {
				fail("Claude /recreate needs a managed-direct launch and the exact transcript in its pinned profile. Nothing was sent.")
			}
			return
		}
		version, fingerprint = managedClaudeProvenanceVersion, managed.Fingerprint()
	} else if binding.conv.Runtime == agents.Codex {
		managed, err := d.managedCodexLaunch()
		if err != nil || !managed.MatchesTranscript(binding.conv.NativeID, binding.conv.Transcript) {
			fail("Codex /recreate needs a managed-direct launch and the exact transcript in its pinned CODEX_HOME. Nothing was sent.")
			return
		}
		version, fingerprint = managedCodexProvenanceVersion, managed.Fingerprint()
	}
	if topic := d.checkTopic(binding.thread); topic != topicCheckPresent {
		if topic == topicCheckDeleted {
			d.detachDeletedTopic(binding)
			fail("The Telegram topic was deleted; " + name + " was not stopped or replaced.")
		} else {
			fail("The Telegram topic could not be verified; " + name + " was not stopped.")
		}
		return
	}

	op := recreateOperation{
		Version: version, ThreadID: binding.thread.ID, ChatID: binding.thread.ChatID,
		MessageThreadID: binding.thread.MessageThreadID, ConversationID: binding.conv.ID, PaneID: binding.pane.ID,
		Host: binding.pane.Host, Session: binding.pane.Session, Block: binding.pane.Block, PID: binding.pane.PID,
		ProcessName: binding.pane.ProcessName, Runtime: binding.conv.Runtime, NativeID: binding.conv.NativeID,
		Transcript: binding.conv.Transcript, CWD: binding.conv.CWD,
		LauncherFingerprint: fingerprint, CreatedAt: d.now(),
	}
	if (op.Runtime == agents.Claude || op.Runtime == agents.Codex) && !d.recreatePaneRetained(ctx, binding.pane, op) {
		if op.ProcessName == "cux" {
			fail("This cux pane has no managed-cux launch proof. Nothing was sent; start a new pane with /new cux.")
		} else {
			fail("This " + name + " pane is not proven to have a managed-direct launch. Nothing was sent; start a new pane with /new " + string(op.Runtime) + ".")
		}
		return
	}
	if err := d.checkRecreateTarget(ctx, op); err != nil {
		fail("The exact idle " + name + " process is no longer in front; nothing was sent.")
		return
	}
	unlockInput, err := d.beginPaneInput(ctx, op.Session, op.Block)
	if err != nil {
		fail(err.Error())
		return
	}
	defer unlockInput()
	if op.Runtime == agents.Pi && !d.recreatePaneRetained(ctx, binding.pane, op) {
		fail("This " + name + " pane is not proven to stay open after exit. Nothing was sent; start " + name + " with the current rex-tg workflow before using /recreate.")
		return
	}
	check := func() error {
		if err := d.checkRecreateTarget(ctx, op); err != nil {
			return err
		}
		if op.Runtime == agents.Claude {
			if !op.ExpiresAt.IsZero() && !d.now().Before(op.ExpiresAt) {
				return errors.New("the Claude exit intent expired")
			}
			if err := d.checkClaudeRecreateIdle(ctx, op); err != nil {
				return err
			}
		}
		if op.Runtime == agents.Codex {
			if !op.ExpiresAt.IsZero() && !d.now().Before(op.ExpiresAt) {
				return errors.New("the Codex exit intent expired")
			}
			if err := d.checkCodexRecreateIdle(ctx, op); err != nil {
				return err
			}
		}
		// Owner last, after the Rex and store checks above.
		return d.ownerCheck(ctx)
	}
	if runtime.settle != nil {
		if _, err := runtime.settle(d, ctx, binding.pane, check); err != nil {
			fail("The " + name + " input editor could not be safely settled; nothing was sent.")
			return
		}
	}
	if err := check(); err != nil {
		fail("The exact idle " + name + " process changed; nothing was sent.")
		return
	}
	if _, err := d.captureStableRecreatePrompt(ctx, binding.pane, func(screen string) bool {
		return runtime.neutralPrompt(screen, op.CWD)
	}); err != nil {
		fail("Could not verify " + name + "'s neutral empty idle prompt; nothing was sent.")
		return
	}
	if err := d.deliveryCheck(ctx, th.ID, 0, binding.pane); err != nil {
		fail("The topic or " + name + " process changed; nothing was sent.")
		return
	}
	queued, err = d.st.QueuedInbound(ctx, th.ID)
	if err != nil || len(queued) != 0 {
		fail("A message is waiting; nothing was sent.")
		return
	}
	alerts, err = d.st.OpenAlerts(ctx, th.ID)
	if err != nil || len(alerts) != 0 {
		fail("A prompt is open; nothing was sent.")
		return
	}
	if _, err := d.captureStableRecreatePrompt(ctx, binding.pane, func(screen string) bool {
		return runtime.neutralPrompt(screen, op.CWD)
	}); err != nil {
		fail("Could not verify " + name + "'s neutral empty idle prompt; nothing was sent.")
		return
	}

	if op.Runtime == agents.Claude || op.Runtime == agents.Codex {
		if err := check(); err != nil {
			fail("The exact idle " + name + " process changed; nothing was sent.")
			return
		}
	}
	// This durable intent is written before any non-retryable exit input.
	op.Phase = recreateExitSent
	exitIntentWait := d.timing.RecreateExitWait + 2*d.timing.NewAgentPoll
	if op.Runtime == agents.Claude || op.Runtime == agents.Codex {
		exitIntentWait += d.cfg.Input(op.Runtime).PasteEnterDelay.Duration + 2*d.timing.VimPoll
	}
	op.ExpiresAt = d.now().Add(exitIntentWait)
	// Fence the conversation before there can be a durable exit intent.
	d.requireRecreateResume(op)
	if err := d.saveRecreateOperation(op); err != nil {
		d.reg.ClearRecreateResumeTarget(op.ConversationID)
		d.log.Warn("recreate: save exit intent", "thread", th.ID, "err", err)
		fail("The restart intent could not be saved; nothing was sent.")
		return
	}
	if err := check(); err != nil {
		_ = d.completeRecreateOperation(op)
		fail("The exact " + name + " process changed before " + runtime.exitAction + "; nothing was sent.")
		return
	}
	if topic := d.checkTopic(binding.thread); topic != topicCheckPresent {
		_ = d.completeRecreateOperation(op)
		if topic == topicCheckDeleted {
			d.detachDeletedTopic(binding)
			fail("The Telegram topic was deleted; " + name + " was not stopped or replaced.")
		} else {
			fail("The Telegram topic could not be verified; " + name + " was not stopped.")
		}
		return
	}
	if _, err := d.captureStableRecreatePrompt(ctx, binding.pane, func(screen string) bool {
		return runtime.neutralPrompt(screen, op.CWD)
	}); err != nil {
		_ = d.completeRecreateOperation(op)
		fail("Could not verify " + name + "'s neutral empty idle prompt; nothing was sent.")
		return
	}
	if err := check(); err != nil {
		_ = d.completeRecreateOperation(op)
		fail("The exact " + name + " process changed before " + runtime.exitAction + "; nothing was sent.")
		return
	}
	if err := runtime.triggerExit(d, ctx, op, binding.pane, func() error {
		if d.checkTopic(binding.thread) != topicCheckPresent || !d.now().Before(op.ExpiresAt) {
			return errors.New("the topic or durable exit intent could not be rechecked")
		}
		return check()
	}); err != nil {
		if errors.Is(err, errClaudeNeutralBeforeExit) || errors.Is(err, errCodexNeutralBeforeExit) {
			_ = d.completeRecreateOperation(op)
			fail("Could not verify " + name + "'s neutral empty idle prompt; nothing was sent.")
			return
		}
		d.log.Warn("recreate: exit input outcome unknown", "thread", th.ID, "runtime", op.Runtime, "err", err)
		fail(runtime.exitAction + " may have reached " + name + ", but its exit is unknown. Nothing was retried or relaunched; inspect the pane and /agents.")
		return
	}

	if !d.waitRecreateExit(ctx, op) {
		if d.oldRecreateProcessStillForeground(ctx, op) {
			_ = d.completeRecreateOperation(op)
			fail(name + " did not exit before the bounded wait ended. Nothing was sent again or relaunched.")
		} else {
			fail(runtime.exitAction + " was sent once, but " + name + "'s exit could not be confirmed. Nothing was relaunched; inspect the pane and /agents.")
		}
		return
	}
	op.Phase = recreateExitObserved
	op.ExpiresAt = time.Time{}
	if err := d.saveRecreateOperation(op); err != nil {
		d.log.Warn("recreate: save observed exit", "thread", th.ID, "err", err)
		fail(name + " exited, but its restart state could not be saved. No resume was launched.")
		return
	}
	if !d.waitRecreateTopicOffline(ctx, op) {
		fail(name + " exited, but its topic did not reach the expected offline state. No resume was launched.")
		return
	}
	if !d.validateOfflineRecreate(op) {
		_ = d.completeRecreateOperation(op)
		fail("The topic or original Rex pane changed after " + name + " exited. No resume was launched.")
		return
	}
	offlineThread, err := d.st.Thread(ctx, op.ThreadID)
	if err != nil {
		fail("The original topic could not be rechecked. No resume was launched.")
		return
	}
	switch d.checkTopic(offlineThread) {
	case topicCheckPresent:
	case topicCheckDeleted:
		if b, ok := d.topicBinding(op.ThreadID, op.ConversationID); ok {
			d.detachDeletedTopic(b)
		}
		_ = d.completeRecreateOperation(op)
		fail("The Telegram topic was deleted after " + name + " exited; no replacement was made.")
		return
	default:
		_ = d.completeRecreateOperation(op)
		fail("The Telegram topic could not be verified after " + name + " exited. No resume was launched.")
		return
	}
	if !d.validateOfflineRecreate(op) {
		_ = d.completeRecreateOperation(op)
		fail("The original topic changed before launch. No resume was launched.")
		return
	}

	started, launchErr := d.launchRecreateResume(ctx, &op, launch, runtime)
	if launchErr != nil {
		d.log.Warn("recreate: launch exact resume", "thread", th.ID, "runtime", op.Runtime, "err", launchErr)
		if op.Phase != recreateLaunchIssued {
			_ = d.completeRecreateOperation(op)
			fail(name + " exited, but the exact resume could not be started. The old topic remains open.")
		} else {
			fail("The resume launch outcome is unknown. It will not be repeated; inspect the new tab and /agents.")
		}
		return
	}
	op.NewWindow, op.NewBlock = started.WindowID, started.BlockID
	if err := d.saveRecreateOperation(op); err != nil {
		d.log.Warn("recreate: save started tab", "thread", th.ID, "err", err)
		fail("The resume tab may have started, but its outcome could not be saved. It will not be repeated; inspect /agents.")
		return
	}
	d.requireRecreateResume(op)
	if !d.waitExactRecreateResume(ctx, op) {
		fail(name + " started in a new tab, but the exact native session and transcript were not confirmed. It was not attached to this topic or relaunched.")
		return
	}
	if err := d.completeRecreateOperation(op); err != nil {
		d.log.Warn("recreate: complete operation", "thread", th.ID, "err", err)
	}
	reply("♻️ " + name + " resumed the same session in a new tab. This topic and its history were kept.")
}

type recreateRuntime struct {
	name          string
	adapter       agents.Adapter
	neutralPrompt func(string, string) bool
	settle        func(*daemon, context.Context, store.Pane, func() error) (bool, error)
	triggerExit   func(*daemon, context.Context, recreateOperation, store.Pane, func() error) error
	exitAction    string
	resumeCommand func([]string, recreateOperation) []string
}

func recreateRuntimeFor(rt agents.Runtime) (recreateRuntime, bool) {
	switch rt {
	case agents.Pi:
		return recreateRuntime{
			name: "Pi", adapter: pi.New(), neutralPrompt: func(screen, _ string) bool { return piNeutralEmptyPrompt(screen) },
			settle: func(d *daemon, ctx context.Context, pane store.Pane, check func() error) (bool, error) {
				return d.settlePiVimChecked(ctx, pane, vimNormal, check)
			},
			triggerExit: func(d *daemon, ctx context.Context, _ recreateOperation, pane store.Pane, check func() error) error {
				if err := check(); err != nil {
					return err
				}
				return d.rx.SendKeys(ctx, pane.Session, pane.Block, "ctrl+d")
			},
			exitAction: "Ctrl+D",
			resumeCommand: func(launch []string, op recreateOperation) []string {
				return piResumeCommand(launch, op.Transcript)
			},
		}, true
	case agents.Claude:
		return recreateRuntime{
			name: "Claude Code", adapter: claude.New(), neutralPrompt: func(screen, _ string) bool { return claudeNeutralEmptyPrompt(screen) },
			// Do not settle a non-neutral Claude editor by sending Escape.
			triggerExit: (*daemon).triggerClaudeRecreateExit, exitAction: "/exit",
		}, true
	case agents.Codex:
		return recreateRuntime{
			name: "Codex", adapter: codex.New(), neutralPrompt: codexNeutralEmptyPrompt,
			triggerExit: (*daemon).triggerCodexRecreateExit, exitAction: "/quit",
		}, true
	default:
		return recreateRuntime{}, false
	}
}

func verifyRecreateTranscript(conv store.Conversation, adapter agents.Adapter) error {
	if conv.Runtime == agents.Claude && !validClaudeRecreateIdentity(conv.NativeID, conv.Transcript) {
		return errors.New("not an exact Claude transcript identity")
	}
	f, err := os.Open(conv.Transcript)
	if err != nil {
		return err
	}
	defer f.Close()
	h, err := adapter.ReadHeader(f)
	if err != nil {
		return err
	}
	if h.SessionID != conv.NativeID || h.CWD != conv.CWD {
		return errors.New("transcript identity changed")
	}
	return nil
}

func launcherFingerprint(argv []string) string {
	b, _ := json.Marshal(argv)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func piResumeCommand(launch []string, transcript string) []string {
	cmd := append([]string(nil), launch...)
	return append(cmd, "--session", transcript)
}

func piNeutralEmptyPrompt(screen string) bool {
	if strings.TrimSpace(screen) == "" || screenHasPrompt(lastLines(screen, alertLines), nil) {
		return false
	}
	lines := strings.Split(strings.TrimRight(screen, "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if line == ">" || (strings.HasPrefix(line, "│") && strings.HasSuffix(line, "│") && strings.TrimSpace(strings.Trim(line, "│ ")) == ">") {
			return true
		}
		break
	}
	return piNeutralEmptyPiEditor(lines)
}

func piNeutralEmptyPiEditor(lines []string) bool {
	if len(lines) < 5 {
		return false
	}
	// Pi 1.8 frames its empty editor between matching horizontal rules and
	// places the cwd and model/context indicators immediately beneath it.
	separator := strings.TrimSpace(lines[len(lines)-3])
	if len(separator) < 20 || strings.Trim(separator, "─") != "" ||
		strings.TrimSpace(lines[len(lines)-2]) == "" ||
		strings.TrimSpace(lines[len(lines)-1]) == "" {
		return false
	}
	if strings.TrimSpace(lines[len(lines)-5]) != separator || strings.TrimSpace(lines[len(lines)-4]) != "" {
		return false
	}
	cwd := strings.TrimSpace(lines[len(lines)-2])
	if !strings.HasPrefix(cwd, "/") || strings.ContainsAny(cwd, "\t\r") {
		return false
	}
	footer := strings.TrimSpace(lines[len(lines)-1])
	return strings.Contains(footer, "(auto)") || strings.Contains(footer, "(thinking)")
}

func (d *daemon) captureStableRecreatePrompt(ctx context.Context, pane store.Pane, matches func(string) bool) (string, error) {
	first, err := d.rx.Capture(ctx, pane.Session, pane.Block)
	if err != nil || !matches(first) {
		return "", errors.New("not at the verified prompt")
	}
	if !sleepCtx(ctx, d.timing.VimPoll) {
		return "", ctx.Err()
	}
	second, err := d.rx.Capture(ctx, pane.Session, pane.Block)
	if err != nil || first != second || !matches(second) {
		return "", errors.New("prompt was not stable")
	}
	return second, nil
}

func (d *daemon) checkRecreateTarget(ctx context.Context, op recreateOperation) error {
	var executable string
	if op.Runtime == agents.Claude {
		managed, err := d.managedClaudeProcessLaunch(op.ProcessName)
		if err != nil || op.Version != managedClaudeProvenanceVersion || managed.Fingerprint() != op.LauncherFingerprint ||
			!managed.MatchesTranscript(op.CWD, op.NativeID, op.Transcript) ||
			!d.recreatePaneRetained(ctx, store.Pane{Host: op.Host, Session: op.Session, Block: op.Block}, op) {
			return errors.New("the Claude managed launch or pinned profile changed")
		}
		executable = managed.Executable
	} else if op.Runtime == agents.Codex {
		managed, err := d.managedCodexLaunch()
		if err != nil || op.Version != managedCodexProvenanceVersion || managed.Fingerprint() != op.LauncherFingerprint ||
			!managed.MatchesTranscript(op.NativeID, op.Transcript) ||
			!d.recreatePaneRetained(ctx, store.Pane{Host: op.Host, Session: op.Session, Block: op.Block}, op) {
			return errors.New("the Codex managed launch or pinned profile changed")
		}
		executable = managed.Executable
	}
	return d.checkRecreateForeground(ctx, op, executable)
}

func (d *daemon) checkRecreateForeground(ctx context.Context, op recreateOperation, executable string) error {
	if d.paused.Load() {
		return errPausedBefore
	}
	proc, err := d.rx.Process(ctx, op.Session, op.Block)
	if err != nil {
		return err
	}
	if proc.Foreground.PID != op.PID || proc.Foreground.Name != op.ProcessName || proc.Foreground.CWD != op.CWD ||
		!registry.AgentInFront(proc, op.PID, op.ProcessName) {
		return errors.New("agent is not the expected foreground process")
	}
	rt, ok := registry.Detect(d.rules, proc.Foreground)
	if !ok || rt != op.Runtime {
		return errors.New("foreground process runtime changed")
	}
	if executable != "" && !proc.DirectExecutable(op.PID, executable) {
		return errors.New("the pinned Claude executable is not the direct foreground Rex child")
	}
	return d.checkRecreateBinding(ctx, op)
}

func (d *daemon) checkRecreateBinding(ctx context.Context, op recreateOperation) error {
	if d.paused.Load() {
		return errPausedBefore
	}
	current, conv, ok, err := d.st.CurrentTopicConversation(ctx, op.ThreadID, op.ConversationID)
	if err != nil || !ok || current.Status != store.ThreadLive || current.ChatID != op.ChatID || current.MessageThreadID != op.MessageThreadID ||
		conv.Runtime != op.Runtime || conv.NativeID != op.NativeID || conv.Transcript != op.Transcript || conv.CWD != op.CWD {
		return errors.New("recreate topic binding changed")
	}
	pane, err := d.st.Pane(ctx, op.PaneID)
	if err != nil || pane.ConversationID != op.ConversationID || !pane.GoneAt.IsZero() || pane.Source != store.SourceHook ||
		pane.Host != op.Host || pane.Session != op.Session || pane.Block != op.Block || pane.PID != op.PID || pane.ProcessName != op.ProcessName {
		return errors.New("recreate pane binding changed")
	}
	return ctx.Err()
}

// recreatePaneRetained accepts only panes from a rex-tg launch path known to
// request Rex's native keep-open behavior. A process-name guess is not proof.
func (d *daemon) recreatePaneRetained(ctx context.Context, pane store.Pane, op recreateOperation) bool {
	who, err := d.rx.Whoami(ctx)
	return err == nil && d.recreatePaneRetainedBy(ctx, pane, op, who)
}

func (d *daemon) recreatePaneRetainedBy(ctx context.Context, pane store.Pane, op recreateOperation, who rex.Whoami) bool {
	// Registry panes are local logical records; keep-open provenance uses Rex's
	// authenticated physical host identity instead.
	if pane.Host != "local" || who.InstanceID == "" || who.HostID == "" {
		return false
	}
	if op.Runtime == agents.Claude {
		p, ok := d.managedClaudeProvenance(ctx, who, pane.Session, pane.Block, op.LauncherFingerprint)
		return ok && op.Version == managedClaudeProvenanceVersion && p.PID == op.PID
	}
	if op.Runtime == agents.Codex {
		p, ok := d.managedCodexProvenance(ctx, who, pane.Session, pane.Block, op.LauncherFingerprint)
		return ok && op.Version == managedCodexProvenanceVersion && p.PID == op.PID
	}
	text, ok, err := d.st.Get(ctx, keepOpenProvenanceKey(who.HostID, pane.Session, pane.Block))
	if err != nil || !ok {
		return false
	}
	var provenance keepOpenProvenance
	if json.Unmarshal([]byte(text), &provenance) != nil || provenance.Version != 1 ||
		provenance.Instance != who.InstanceID || provenance.Host != who.HostID || provenance.Session != pane.Session ||
		provenance.Block != pane.Block || provenance.Runtime != op.Runtime ||
		provenance.Launcher != op.LauncherFingerprint {
		return false
	}
	return true
}

func (d *daemon) waitRecreateExit(ctx context.Context, op recreateOperation) bool {
	deadline := time.Now().Add(d.timing.RecreateExitWait)
	for {
		if ctx.Err() != nil {
			return false
		}
		proc, err := d.rx.Process(ctx, op.Session, op.Block)
		if err == nil && recreateExitConfirmed(proc, op.PID) {
			return true
		}
		if rex.IsGone(err) {
			return false
		}
		if !time.Now().Before(deadline) {
			return false
		}
		if !sleepCtx(ctx, d.timing.NewAgentPoll) {
			return false
		}
	}
}

func recreateExitConfirmed(proc rex.Process, expectedPID int) bool {
	if expectedPID <= 0 || proc.LastExit == nil || proc.Foreground.PID == expectedPID {
		return false
	}
	for _, p := range proc.Ancestors {
		if p.PID == expectedPID {
			return false
		}
	}
	return proc.Child == nil || proc.Child.PID != expectedPID
}

func (d *daemon) oldRecreateProcessStillForeground(ctx context.Context, op recreateOperation) bool {
	proc, err := d.rx.Process(ctx, op.Session, op.Block)
	return err == nil && proc.Foreground.PID == op.PID && proc.Foreground.Name == op.ProcessName
}

func (d *daemon) waitRecreateTopicOffline(ctx context.Context, op recreateOperation) bool {
	deadline := time.Now().Add(max(d.timing.RecreateExitWait, d.timing.NewAgentWait))
	for {
		th, err := d.st.Thread(ctx, op.ThreadID)
		if err == nil && th.Status == store.ThreadOffline && th.CurrentConversationID == op.ConversationID {
			return true
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			return false
		}
		if !sleepCtx(ctx, d.timing.NewAgentPoll) {
			return false
		}
	}
}

func (d *daemon) validateOfflineRecreate(op recreateOperation) bool {
	th, conv, ok, err := d.st.CurrentTopicConversation(d.ctx, op.ThreadID, op.ConversationID)
	if err != nil || !ok || th.Status != store.ThreadOffline || th.ChatID != op.ChatID || th.MessageThreadID != op.MessageThreadID ||
		conv.Runtime != op.Runtime || conv.NativeID != op.NativeID || conv.Transcript != op.Transcript || conv.CWD != op.CWD {
		return false
	}
	pane, err := d.st.Pane(d.ctx, op.PaneID)
	if err != nil || pane.ID != op.PaneID || pane.Host != op.Host || pane.Session != op.Session || pane.Block != op.Block ||
		pane.ConversationID != 0 || pane.LastConversationID != op.ConversationID || !pane.GoneAt.IsZero() {
		return false
	}
	proc, err := d.rx.Process(d.ctx, op.Session, op.Block)
	if err != nil || !recreateExitConfirmed(proc, op.PID) {
		return false
	}
	if (op.Runtime == agents.Claude || op.Runtime == agents.Codex) && (proc.Foreground.PID != 0 || proc.Child != nil) {
		return false // a direct, retained managed block has no shell after exit
	}
	if _, isAgent := registry.Detect(d.rules, proc.Foreground); isAgent {
		return false
	}
	return true
}

func (d *daemon) launchRecreateResume(ctx context.Context, op *recreateOperation, launch []string, runtime recreateRuntime) (rex.Started, error) {
	if (op.Runtime == agents.Claude || op.Runtime == agents.Codex) && op.Phase != recreateExitObserved {
		return rex.Started{}, errors.New("the exact managed agent exit has not been observed or launch was already issued")
	}
	if op.Runtime != agents.Claude && op.Runtime != agents.Codex && (launcherFingerprint(launch) != op.LauncherFingerprint || len(launch) == 0 || launch[0] == "") {
		return rex.Started{}, errors.New("configured launcher changed")
	}
	if !filepath.IsAbs(op.CWD) || !filepath.IsAbs(op.Transcript) || op.Runtime != runtime.adapter.Runtime() {
		return rex.Started{}, errors.New("invalid exact resume identity")
	}
	var started rex.Started
	called := false
	d.newMu.Lock()
	defer d.newMu.Unlock()
	err := WithNewSessionLock(ctx, d.cfg.State.Dir, func() error {
		sessions, err := d.rx.Sessions(ctx)
		if err != nil {
			return err
		}
		found := false
		for _, s := range sessions {
			if s.ID == op.Session {
				found = true
				break
			}
		}
		if !found {
			return errors.New("original Rex session is absent")
		}
		before, err := d.rx.Whoami(ctx)
		if err != nil || before.HostID == "" || before.InstanceID == "" {
			return errors.New("cannot verify Rex identity before keep-open launch")
		}
		tab := rex.Tab{Label: "recreate · " + string(op.Runtime), CWD: op.CWD, KeepOpen: true}
		var managed claude.ManagedLaunch
		var managedCodexLaunch codex.ManagedLaunch
		if op.Runtime == agents.Claude {
			managed, err = d.managedClaudeProcessLaunch(op.ProcessName)
			conv := store.Conversation{Runtime: op.Runtime, NativeID: op.NativeID, Transcript: op.Transcript, CWD: op.CWD}
			if err != nil || op.Version != managedClaudeProvenanceVersion || managed.Fingerprint() != op.LauncherFingerprint ||
				!managed.MatchesTranscript(op.CWD, op.NativeID, op.Transcript) ||
				!d.validateOfflineRecreate(*op) || verifyRecreateTranscript(conv, runtime.adapter) != nil ||
				!d.recreatePaneRetainedBy(ctx, store.Pane{Host: op.Host, Session: op.Session, Block: op.Block}, *op, before) {
				return errors.New("original Claude pane or launcher changed before resume")
			}
			tab.Command, tab.Direct = managed.Argv(op.NativeID), true
		} else if op.Runtime == agents.Codex {
			managedCodexLaunch, err = d.managedCodexLaunch()
			conv := store.Conversation{Runtime: op.Runtime, NativeID: op.NativeID, Transcript: op.Transcript, CWD: op.CWD}
			if err != nil || op.Version != managedCodexProvenanceVersion || managedCodexLaunch.Fingerprint() != op.LauncherFingerprint ||
				!managedCodexLaunch.MatchesTranscript(op.NativeID, op.Transcript) ||
				!d.validateOfflineRecreate(*op) || verifyRecreateTranscript(conv, runtime.adapter) != nil ||
				!d.recreatePaneRetainedBy(ctx, store.Pane{Host: op.Host, Session: op.Session, Block: op.Block}, *op, before) {
				return errors.New("original Codex pane or launcher changed before resume")
			}
			tab.Command, tab.Direct = managedCodexLaunch.ResumeArgv(op.NativeID), true
		} else {
			tab.Command = runtime.resumeCommand(launch, *op)
		}
		issued := *op
		issued.Phase = recreateLaunchIssued
		if err := d.saveRecreateOperation(issued); err != nil {
			return err
		}
		*op = issued
		if err := d.ownerCheck(ctx); err != nil {
			return err
		}
		called = true
		started, err = d.rx.NewWindow(ctx, op.Session, tab)
		if err != nil {
			return err
		}
		if started.SessionID != op.Session || started.BlockID == "" || started.BlockID == op.Block {
			return errors.New("the Rex reply did not identify a distinct replacement block")
		}
		// Persist the same launcher pin as the original pane, with the new block and PID.
		if op.Runtime == agents.Claude {
			return d.rememberManagedClaude(ctx, started, managed, before, op.CWD, op.PID)
		}
		if op.Runtime == agents.Codex {
			return d.rememberManagedCodex(ctx, started, managedCodexLaunch, before, op.CWD, op.PID)
		}
		if err := d.rememberKeepOpen(started, op.Runtime, launch, before); err != nil {
			return fmt.Errorf("verify resumed pane identity: %w", err)
		}
		return nil
	})
	if err != nil {
		if !called {
			return rex.Started{}, err
		}
		return rex.Started{}, fmt.Errorf("resume launch may have happened: %w", err)
	}
	return started, nil
}

func (d *daemon) requireRecreateResume(op recreateOperation) {
	block := ""
	if op.Phase == recreateLaunchIssued && op.NewBlock != op.Block {
		block = op.NewBlock
	}
	target := registry.RecreateResumeTarget{
		Host: op.Host, Session: op.Session, Block: block, OldBlock: op.Block, OldPID: op.PID,
		ThreadID: op.ThreadID, ChatID: op.ChatID, MessageThreadID: op.MessageThreadID,
	}
	if op.Runtime == agents.Claude && block != "" {
		launch, p, ok := d.managedClaudeResumePin(d.ctx, op)
		if ok {
			target.PID, target.Executable = p.PID, launch.Executable
		} else {
			target.Block = ""
		}
	} else if op.Runtime == agents.Codex && block != "" {
		launch, p, ok := d.managedCodexResumePin(d.ctx, op)
		if ok {
			target.PID, target.Executable = p.PID, launch.Executable
			pinned := p
			target.Verify = func(ctx context.Context) bool {
				_, current, valid := d.managedCodexResumePin(ctx, op)
				return valid && current.PID == pinned.PID && current.Window == pinned.Window
			}
		} else {
			target.Block = ""
		}
	}
	d.reg.RequireRecreateResumeTarget(op.ConversationID, target)
}

func (d *daemon) waitExactRecreateResume(ctx context.Context, op recreateOperation) bool {
	deadline := time.Now().Add(d.timing.NewAgentWait)
	for ctx.Err() == nil {
		if d.recreateResumeConfirmed(ctx, op) {
			return true
		}
		if op.Runtime == agents.Codex {
			started, adopted := d.tryCodexStatusRecreateResume(ctx, op)
			if adopted {
				return true
			}
			if started {
				return false // an uncertain /status result is never retried or recovered by input
			}
		}
		if !time.Now().Before(deadline) || !sleepCtx(ctx, d.timing.NewAgentPoll) {
			return false
		}
	}
	return false
}

func (d *daemon) recreateResumeConfirmed(ctx context.Context, op recreateOperation) bool {
	if op.Phase != recreateLaunchIssued || op.NewBlock == "" || op.NewBlock == op.Block {
		return false
	}
	th, conv, current, err := d.recreateOperationTopic(ctx, op)
	if err != nil || !current || th.Status != store.ThreadLive {
		return false
	}
	pane, found, err := d.st.PaneByBlock(ctx, op.Host, op.NewBlock)
	if err != nil || !found || pane.Session != op.Session || pane.ID == op.PaneID || pane.ConversationID != conv.ID ||
		pane.PID <= 0 || pane.PID == op.PID || pane.Source != store.SourceHook && pane.Source != store.SourceVerifiedStatus || !pane.GoneAt.IsZero() {
		return false
	}
	proc, err := d.rx.Process(ctx, pane.Session, pane.Block)
	if err != nil || proc.Foreground.PID != pane.PID || !registry.AgentInFront(proc, pane.PID, pane.ProcessName) {
		return false
	}
	rt, detected := registry.Detect(d.rules, proc.Foreground)
	if !detected || rt != op.Runtime || proc.Foreground.CWD != op.CWD {
		return false
	}
	if op.Runtime == agents.Codex {
		launch, provenance, ok := d.managedCodexResumePin(ctx, op)
		return ok && provenance.PID == pane.PID && proc.DirectExecutable(pane.PID, launch.Executable) &&
			verifyRecreateTranscript(conv, codex.New()) == nil
	}
	if op.Runtime != agents.Claude {
		return true
	}
	launch, p, ok := d.managedClaudeResumePin(ctx, op)
	return ok && p.PID == pane.PID && proc.DirectExecutable(p.PID, launch.Executable) && verifyRecreateTranscript(conv, claude.New()) == nil
}

func (d *daemon) loadRecreateOperation(threadID int64) (recreateOperation, bool, error) {
	d.recreateMu.Lock()
	defer d.recreateMu.Unlock()
	text, ok, err := d.st.Get(d.ctx, recreateOperationKey(threadID))
	if err != nil || !ok {
		return recreateOperation{}, ok, err
	}
	var op recreateOperation
	if err := json.Unmarshal([]byte(text), &op); err != nil || !op.knownVersion() || op.ThreadID != threadID {
		if err == nil {
			err = errors.New("invalid operation record")
		}
		return recreateOperation{}, true, err
	}
	return op, true, nil
}

func (d *daemon) saveRecreateOperation(op recreateOperation) error {
	b, err := json.Marshal(op)
	if err != nil {
		return err
	}
	d.recreateMu.Lock()
	defer d.recreateMu.Unlock()
	return d.st.Set(d.ctx, recreateOperationKey(op.ThreadID), string(b))
}

func (d *daemon) completeRecreateOperation(op recreateOperation) error {
	op.Phase = recreateComplete
	if err := d.saveRecreateOperation(op); err != nil {
		return err
	}
	d.reg.ClearRecreateResumeTarget(op.ConversationID)
	d.recreateMu.Lock()
	defer d.recreateMu.Unlock()
	return d.st.Delete(d.ctx, recreateOperationKey(op.ThreadID))
}

func (op recreateOperation) knownVersion() bool {
	return op.Version == 1 || op.Runtime == agents.Claude && op.Version == managedClaudeProvenanceVersion ||
		op.Runtime == agents.Codex && op.Version == managedCodexProvenanceVersion
}

func (op recreateOperation) validIdentity() bool {
	_, supported := recreateRuntimeFor(op.Runtime)
	return supported && op.knownVersion() && op.ThreadID > 0 && op.ChatID != 0 && op.MessageThreadID > 0 && op.ConversationID > 0 &&
		op.PaneID > 0 && op.Host != "" && op.Session != "" && op.Block != "" && op.PID > 0 && op.ProcessName != "" &&
		op.NativeID != "" && op.Transcript != "" && op.CWD != "" && op.LauncherFingerprint != "" &&
		(op.Runtime != agents.Claude || validClaudeRecreateIdentity(op.NativeID, op.Transcript))
}

func (d *daemon) recreateOperationTopic(ctx context.Context, op recreateOperation) (store.Thread, store.Conversation, bool, error) {
	if !op.validIdentity() || op.Runtime == agents.Claude && op.Version != managedClaudeProvenanceVersion ||
		op.Runtime == agents.Codex && op.Version != managedCodexProvenanceVersion {
		return store.Thread{}, store.Conversation{}, false, nil
	}
	th, conv, current, err := d.st.CurrentTopicConversation(ctx, op.ThreadID, op.ConversationID)
	if err != nil {
		return store.Thread{}, store.Conversation{}, false, err
	}
	if !current ||
		th.ChatID != op.ChatID || th.MessageThreadID != op.MessageThreadID || conv.Runtime != op.Runtime ||
		conv.NativeID != op.NativeID || conv.Transcript != op.Transcript || conv.CWD != op.CWD {
		return store.Thread{}, store.Conversation{}, false, nil
	}
	return th, conv, true, nil
}

func (d *daemon) recreateOperationBinding(ctx context.Context, op recreateOperation) (store.Thread, store.Pane, bool) {
	th, _, current, err := d.recreateOperationTopic(ctx, op)
	if err != nil || !current {
		return store.Thread{}, store.Pane{}, false
	}
	pane, err := d.st.Pane(ctx, op.PaneID)
	if err != nil || pane.ID != op.PaneID || pane.Host != op.Host || pane.Session != op.Session || pane.Block != op.Block || !pane.GoneAt.IsZero() {
		return store.Thread{}, store.Pane{}, false
	}
	if pane.ConversationID == op.ConversationID {
		if pane.PID != op.PID || pane.ProcessName != op.ProcessName || pane.Source != store.SourceHook {
			return store.Thread{}, store.Pane{}, false
		}
	} else if pane.ConversationID != 0 || pane.LastConversationID != op.ConversationID {
		return store.Thread{}, store.Pane{}, false
	}
	return th, pane, true
}

func (d *daemon) preserveRestoredOfflineRecreateTopic(th store.Thread) bool {
	op, ok, err := d.loadRecreateOperation(th.ID)
	if err != nil || !ok || op.Phase != recreateExitSent && op.Phase != recreateExitObserved && op.Phase != recreateLaunchIssued ||
		op.Phase == recreateExitSent && !op.ExpiresAt.IsZero() {
		return false
	}
	current, _, valid, err := d.recreateOperationTopic(d.ctx, op)
	return err == nil && valid && current.Status == store.ThreadOffline
}

func (d *daemon) preserveExpectedRecreateExit(c registry.Change) bool {
	if c.Kind != registry.TopicOffline || c.Reason != registry.ReasonAgentExited || c.ThreadID <= 0 || c.ConversationID <= 0 || c.PaneID <= 0 {
		return false
	}
	op, ok, err := d.loadRecreateOperation(c.ThreadID)
	if err != nil || !ok || op.Phase != recreateExitSent && op.Phase != recreateExitObserved && op.Phase != recreateLaunchIssued ||
		op.ThreadID != c.ThreadID || op.ConversationID != c.ConversationID || op.PaneID != c.PaneID ||
		(op.Phase == recreateExitSent && !op.ExpiresAt.IsZero() && d.now().After(op.ExpiresAt)) {
		return false
	}
	th, pane, current := d.recreateOperationBinding(d.ctx, op)
	if !current || th.Status != store.ThreadOffline || pane.ConversationID != 0 || pane.LastConversationID != op.ConversationID {
		return false
	}
	changed := false
	if op.Phase == recreateExitSent {
		op.Phase = recreateExitObserved
		changed = true
	}
	if !op.ExpiresAt.IsZero() {
		op.ExpiresAt = time.Time{}
		changed = true
	}
	// While the worker owns the operation it records the observed exit. A
	// delayed registry event must not overwrite its newer launch record.
	if changed && !d.recreating[c.ThreadID] {
		if err := d.saveRecreateOperation(op); err != nil {
			d.log.Warn("recreate: mark expected exit", "thread", c.ThreadID, "err", err)
			return false
		}
	}
	d.log.Info("preserving topic for its owner-initiated restart", "thread", c.ThreadID, "runtime", op.Runtime)
	return true
}

func (d *daemon) recoverRecreateOperations(ctx context.Context) error {
	keys, err := d.st.KeysWithPrefix(ctx, recreateOperationPrefix)
	if err != nil {
		return fmt.Errorf("list operation records: %w", err)
	}
	for _, key := range keys {
		text, ok, err := d.st.Get(ctx, key)
		if err != nil {
			return fmt.Errorf("read operation record %s: %w", key, err)
		}
		if !ok {
			continue
		}
		var op recreateOperation
		if err := json.Unmarshal([]byte(text), &op); err != nil || !op.knownVersion() || key != recreateOperationKey(op.ThreadID) {
			if err != nil {
				d.log.Warn("recreate: invalid operation record", "key", key, "err", err)
			}
			_ = d.st.Delete(ctx, key)
			continue
		}
		switch op.Phase {
		case recreateComplete:
			_ = d.st.Delete(ctx, key)
		case recreateExitSent:
			if _, _, current := d.recreateOperationBinding(ctx, op); !current {
				_ = d.st.Delete(ctx, key)
				continue
			}
			proc, err := d.rx.Process(ctx, op.Session, op.Block)
			if err == nil && proc.Foreground.PID == op.PID && proc.Foreground.Name == op.ProcessName {
				// The old process is still here: a restart never resumes it automatically.
				_ = d.st.Delete(ctx, key)
				continue
			}
			if err == nil {
				_, agentInFront := registry.Detect(d.rules, proc.Foreground)
				if recreateExitConfirmed(proc, op.PID) && (op.Runtime != agents.Claude || !agentInFront) {
					op.Phase, op.ExpiresAt = recreateExitObserved, time.Time{}
					if err := d.saveRecreateOperation(op); err != nil {
						return fmt.Errorf("recreate: persist observed exit for thread %d: %w", op.ThreadID, err)
					}
					d.requireRecreateResume(op)
					continue
				}
			}
			if op.ExpiresAt.IsZero() {
				// A previous recovery already spent the wait bound. Keep fencing
				// this still-current, uncertain operation on every later startup.
				d.requireRecreateResume(op)
				continue
			}
			if d.now().After(op.ExpiresAt) {
				// Expiry bounds how long we wait for a clean exit, not whether an
				// uncertain outcome may adopt a session. Keep the operation fenced.
				op.ExpiresAt = time.Time{}
				if err := d.saveRecreateOperation(op); err != nil {
					return fmt.Errorf("recreate: retain uncertain exit for thread %d: %w", op.ThreadID, err)
				}
				d.requireRecreateResume(op)
				continue
			}
			// An unknown or replaced target is not an expected exit.
			_ = d.st.Delete(ctx, key)
		case recreateExitObserved, recreateLaunchIssued:
			// Never exit or launch during recovery. The old pane may have closed;
			// the fence belongs to the still-current topic, not to that pane.
			_, _, current, err := d.recreateOperationTopic(ctx, op)
			if err != nil {
				return fmt.Errorf("validate operation for thread %d: %w", op.ThreadID, err)
			}
			if !current {
				_ = d.st.Delete(ctx, key)
				continue
			}
			d.requireRecreateResume(op)
			if d.recreateResumeConfirmed(ctx, op) {
				if err := d.completeRecreateOperation(op); err != nil {
					return fmt.Errorf("recreate: complete resumed thread %d: %w", op.ThreadID, err)
				}
			}
		default:
			_ = d.st.Delete(ctx, key)
		}
	}
	return nil
}

func (d *daemon) clearCompletedRecreateOnResume(c registry.Change) {
	// A correct hook can arrive after the command has timed out. Complete only
	// the persisted exact replacement, never an unrelated TopicLive event.
	op, ok, err := d.loadRecreateOperation(c.ThreadID)
	if err != nil || !ok || op.ConversationID != c.ConversationID || !d.recreateResumeConfirmed(d.ctx, op) {
		return
	}
	if err := d.completeRecreateOperation(op); err != nil {
		d.log.Warn("recreate: clear resumed operation", "thread", c.ThreadID, "err", err)
	}
}
