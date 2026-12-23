package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"rex-tg/internal/agents"
	"rex-tg/internal/agents/claude"
	"rex-tg/internal/store"
)

func validClaudeRecreateIdentity(nativeID, transcript string) bool {
	return claude.ValidNativeSessionID(nativeID) && filepath.Base(transcript) == nativeID+".jsonl"
}

func claudeNeutralEmptyPrompt(screen string) bool {
	lines := strings.Split(strings.TrimRight(screen, " \t\r\n"), "\n")
	if !claudeRecreateEditor(lines[:len(lines)-1], "❯\u00a0") || screenHasPrompt(lastLines(screen, alertLines), nil) {
		return false
	}
	footer := strings.TrimSpace(lines[len(lines)-1])
	if strings.HasSuffix(footer, " · ← for agents") &&
		strings.TrimSuffix(footer, " · ← for agents") == "⏵⏵ auto mode on (shift+tab to cycle)" {
		return true
	}
	footer = strings.TrimPrefix(footer, "⏸ manual mode on · ")
	footer = strings.TrimSuffix(footer, " · ← for agents")
	return footer == "? for shortcuts"
}

func claudeExitPrompt(screen string) bool {
	lines := strings.Split(strings.TrimRight(screen, " \t\r\n"), "\n")
	footer := strings.TrimSpace(lines[len(lines)-1])
	switch footer {
	case "⏸ manual mode on", "? for shortcuts",
		"⏵⏵ auto mode on (shift+tab to cycle)",
		"⏵⏵ auto mode on (shift+tab to cycle) · ← for agents":
		lines = lines[:len(lines)-1]
	}
	if !claudeRecreateEditor(lines, "❯\u00a0/exit") || screenHasPrompt(lastLines(screen, alertLines), nil) {
		return false
	}
	// The slash menu must have Exit the CLI selected, not a different
	// completion or a modal. Some versions also show /context under it.
	i := len(lines) - 4
	if i >= 0 && strings.Join(strings.Fields(lines[i]), " ") == "/context Show what fills the context" {
		i--
	}
	return i >= 0 && strings.Join(strings.Fields(lines[i]), " ") == "❯ /exit Exit the CLI"
}

// Claude's alternate screen ends in the two matching rules around the
// single-line editor, then a footer. Do not infer an empty editor from a
// bare prompt glyph, a partial redraw, a footer with extra UI, or a modal.
func claudeRecreateEditor(lines []string, input string) bool {
	n := len(lines)
	if n < 3 {
		return false
	}
	rule := strings.TrimSpace(lines[n-1])
	return strings.Count(rule, "─") >= 20 && strings.Trim(rule, "─") == "" &&
		strings.TrimSpace(lines[n-3]) == rule && lines[n-2] == input
}

func claudeRecreateReadyState(state string) bool {
	return state == "idle" || state == "done"
}

func (d *daemon) checkClaudeRecreateIdle(ctx context.Context, op recreateOperation) error {
	pane, err := d.st.Pane(ctx, op.PaneID)
	if err != nil || pane.Host != op.Host || pane.Source != store.SourceHook || !claudeRecreateReadyState(pane.State) {
		return errors.New("hook-verified Claude idle pane changed")
	}
	ready, _, err := d.reg.Ready(ctx, op.PaneID, d.now())
	if err != nil || !ready {
		return errors.New("the Claude process is no longer safely idle")
	}
	queued, err := d.st.QueuedInbound(ctx, op.ThreadID)
	if err != nil || len(queued) != 0 {
		return errors.New("a message is waiting")
	}
	alerts, err := d.st.OpenAlerts(ctx, op.ThreadID)
	if err != nil || len(alerts) != 0 {
		return errors.New("a prompt is open")
	}
	return nil
}

const (
	claudeRecreateDraftPrefix      = "claude_recreate_draft:"
	claudeRecreateDraftFencePrefix = "claude_recreate_draft_fence:"
)

// New records and locks use Rex's stable block ID. A block can move between
// sessions without becoming a different physical input target.
func claudeRecreateDraftKeys(block string) (string, string) {
	address := "block:" + strconv.Itoa(len(block)) + ":" + block
	return claudeRecreateDraftPrefix + address, claudeRecreateDraftFencePrefix + address
}

// Older records included the session before the block. Keep this layout only
// for migration and lookup; session is not part of the current identity.
func claudeRecreateLegacyDraftKeys(session, block string) (string, string) {
	address := strconv.Itoa(len(session)) + ":" + session + block
	return claudeRecreateDraftPrefix + address, claudeRecreateDraftFencePrefix + address
}

func legacyClaudeDraftAddress(key, prefix string) (address, block string, ok bool) {
	address, ok = strings.CutPrefix(key, prefix)
	if !ok || strings.HasPrefix(address, "block:") {
		return "", "", false
	}
	colon := strings.IndexByte(address, ':')
	if colon <= 0 {
		return "", "", false
	}
	sessionLen, err := strconv.Atoi(address[:colon])
	sessionStart := colon + 1
	if err != nil || sessionLen < 0 || sessionLen > len(address)-sessionStart {
		return "", "", false
	}
	block = address[sessionStart+sessionLen:]
	return address, block, block != ""
}

func (d *daemon) lockPaneInput(_ string, block string) func() {
	lock, _ := d.paneInputLocks.LoadOrStore(block, &sync.Mutex{})
	mu := lock.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func (d *daemon) beginPaneInput(ctx context.Context, session, block string) (func(), error) {
	unlock := d.lockPaneInput(session, block)
	if err := d.checkClaudeRecreateDraft(ctx, session, block); err != nil {
		unlock()
		return nil, err
	}
	if err := d.checkCodexRecreateDraft(ctx, session, block); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

var (
	errClaudeRecreateDraft     = errors.New("a Claude /exit draft may still be in this pane; inspect and clear it in Rex")
	errClaudeNeutralBeforeExit = errors.New("the Claude editor was not neutral before /exit")
)

type claudeDraftRecord struct {
	text   string
	found  bool
	legacy []string
}

func (d *daemon) claudeRecreateDraftRecord(ctx context.Context, block string) (claudeDraftRecord, error) {
	key, fence := claudeRecreateDraftKeys(block)
	text, found, err := d.st.Get(ctx, key)
	if err != nil {
		return claudeDraftRecord{}, err
	}
	backup, fenced, err := d.st.Get(ctx, fence)
	if err != nil || found && fenced && text != backup {
		return claudeDraftRecord{}, errClaudeRecreateDraft
	}
	if !found && fenced {
		text, found = backup, true
	}
	record := claudeDraftRecord{text: text, found: found}
	addresses := make(map[string]struct{})
	for _, prefix := range []string{claudeRecreateDraftPrefix, claudeRecreateDraftFencePrefix} {
		keys, err := d.st.KeysWithPrefix(ctx, prefix)
		if err != nil {
			return claudeDraftRecord{}, errClaudeRecreateDraft
		}
		for _, legacyKey := range keys {
			address, legacyBlock, ok := legacyClaudeDraftAddress(legacyKey, prefix)
			if !ok {
				if strings.HasPrefix(strings.TrimPrefix(legacyKey, prefix), "block:") {
					continue
				}
				return claudeDraftRecord{}, errClaudeRecreateDraft
			}
			if legacyBlock == block {
				addresses[address] = struct{}{}
			}
		}
	}
	for address := range addresses {
		legacyKey, legacyFence := claudeRecreateDraftPrefix+address, claudeRecreateDraftFencePrefix+address
		legacyText, legacyFound, err := d.st.Get(ctx, legacyKey)
		if err != nil {
			return claudeDraftRecord{}, errClaudeRecreateDraft
		}
		legacyBackup, legacyFenced, err := d.st.Get(ctx, legacyFence)
		if err != nil || legacyFound && legacyFenced && legacyText != legacyBackup {
			return claudeDraftRecord{}, errClaudeRecreateDraft
		}
		if !legacyFound && legacyFenced {
			legacyText, legacyFound = legacyBackup, true
		}
		if !legacyFound {
			continue
		}
		if record.found && record.text != legacyText {
			return claudeDraftRecord{}, errClaudeRecreateDraft
		}
		record.text, record.found = legacyText, true
		record.legacy = append(record.legacy, legacyKey, legacyFence)
	}
	if len(record.legacy) != 0 {
		// Install the stable guard before an old key can disappear or the
		// caller can release input after manual cleanup.
		if err := d.st.Set(ctx, key, record.text); err != nil {
			return claudeDraftRecord{}, errClaudeRecreateDraft
		}
		if err := d.st.Set(ctx, fence, record.text); err != nil {
			return claudeDraftRecord{}, errClaudeRecreateDraft
		}
	}
	return record, nil
}

// Call under the block input lock. This record is independent of the restart
// operation: expiry, recovery, and failed bookkeeping cannot drop the guard.
func (d *daemon) checkClaudeRecreateDraft(ctx context.Context, session, block string) error {
	record, err := d.claudeRecreateDraftRecord(ctx, block)
	if err != nil {
		return errClaudeRecreateDraft
	}
	if !record.found {
		return nil
	}
	var op recreateOperation
	if json.Unmarshal([]byte(record.text), &op) != nil || !op.validIdentity() || op.Runtime != agents.Claude ||
		op.Phase != recreateExitSent || op.Block != block {
		return errClaudeRecreateDraft
	}
	proc, err := d.rx.Process(ctx, session, block)
	if err != nil {
		return errClaudeRecreateDraft
	}
	if !recreateExitConfirmed(proc, op.PID) {
		// A moved block keeps its identity; validate it against its current
		// session, but never use that session as the durable draft identity.
		current := op
		current.Session = session
		if d.checkRecreateForeground(ctx, current, "") != nil {
			return errClaudeRecreateDraft
		}
		address := store.Pane{Session: session, Block: block}
		if _, err := d.captureStableRecreatePrompt(ctx, address, claudeNeutralEmptyPrompt); err != nil ||
			d.checkRecreateForeground(ctx, current, "") != nil {
			return errClaudeRecreateDraft
		}
	}
	key, fence := claudeRecreateDraftKeys(block)
	if err := d.st.Delete(ctx, key); err != nil {
		return errClaudeRecreateDraft
	}
	if err := d.st.Delete(ctx, fence); err != nil {
		return errClaudeRecreateDraft
	}
	for _, legacyKey := range record.legacy {
		if err := d.st.Delete(ctx, legacyKey); err != nil {
			return errClaudeRecreateDraft
		}
	}
	return nil
}

func (d *daemon) claudeRecreateExecutable(ctx context.Context, op recreateOperation) (string, error) {
	managed, err := d.managedClaudeProcessLaunch(op.ProcessName)
	if err != nil || op.Version != managedClaudeProvenanceVersion || managed.Fingerprint() != op.LauncherFingerprint ||
		!managed.MatchesTranscript(op.CWD, op.NativeID, op.Transcript) ||
		!d.recreatePaneRetained(ctx, store.Pane{Host: op.Host, Session: op.Session, Block: op.Block}, op) {
		return "", errors.New("the Claude managed launch or pinned profile changed")
	}
	return managed.Executable, nil
}

func (d *daemon) triggerClaudeRecreateExit(ctx context.Context, op recreateOperation, pane store.Pane, check func() error) error {
	body, err := json.Marshal(op)
	if err != nil {
		return err
	}
	intent := string(body)
	draftKey, draftFence := claudeRecreateDraftKeys(op.Block)
	matches := func(key string) bool {
		value, found, err := d.st.Get(ctx, key)
		return err == nil && found && value == intent
	}
	if err := check(); err != nil {
		return err
	}
	executable, err := d.claudeRecreateExecutable(ctx, op)
	if err != nil {
		return err
	}
	if !d.now().Before(op.ExpiresAt) || !matches(recreateOperationKey(op.ThreadID)) {
		return errors.New("the durable Claude exit intent changed")
	}
	if d.paused.Load() || !d.now().Before(op.ExpiresAt) {
		return errors.New("typing paused or the Claude exit intent expired")
	}
	// All slow identity checks precede this strict screen capture. Persist both
	// stable block-keyed guards before Paste, since its reply can be lost.
	if _, err := d.captureStableRecreatePrompt(ctx, pane, claudeNeutralEmptyPrompt); err != nil {
		return errClaudeNeutralBeforeExit
	}
	if err := d.st.Set(ctx, draftKey, intent); err != nil {
		return err
	}
	if err := d.st.Set(ctx, draftFence, intent); err != nil {
		return err
	}
	if !matches(draftKey) || !matches(draftFence) || !matches(recreateOperationKey(op.ThreadID)) ||
		!d.now().Before(op.ExpiresAt) || d.paused.Load() {
		return errors.New("the durable Claude exit intent changed")
	}
	// Keep the foreground and exact topic/pane binding as the last check before
	// the one non-retryable Paste call.
	if err := d.checkRecreateForeground(ctx, op, executable); err != nil {
		return err
	}
	if err := d.ownerCheck(ctx); err != nil {
		return err
	}
	if err := d.rx.Paste(ctx, pane.Session, pane.Block, "/exit"); err != nil {
		return err
	}
	// A lost paste reply or an unverified redraw does not authorize Enter.
	if !sleepCtx(ctx, d.cfg.Input(agents.Claude).PasteEnterDelay.Duration) {
		return ctx.Err()
	}
	if err := check(); err != nil {
		return err
	}
	executable, err = d.claudeRecreateExecutable(ctx, op)
	if err != nil {
		return err
	}
	if !matches(draftKey) || !matches(draftFence) || !matches(recreateOperationKey(op.ThreadID)) ||
		!d.now().Before(op.ExpiresAt) || d.paused.Load() {
		return errors.New("the durable Claude exit intent changed")
	}
	if _, err := d.captureStableRecreatePrompt(ctx, pane, claudeExitPrompt); err != nil {
		return err
	}
	if !matches(draftKey) || !matches(draftFence) || !matches(recreateOperationKey(op.ThreadID)) ||
		!d.now().Before(op.ExpiresAt) || d.paused.Load() {
		return errors.New("the durable Claude exit intent changed")
	}
	// No slow identity or screen checks follow this exact foreground/binding
	// check: Enter is sent once to the block that showed the selected /exit.
	if err := d.checkRecreateForeground(ctx, op, executable); err != nil {
		return err
	}
	if err := d.ownerCheck(ctx); err != nil {
		return err
	}
	return d.rx.SendKeys(ctx, pane.Session, pane.Block, "enter")
}
