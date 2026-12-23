package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"rex-tg/internal/agents"
	"rex-tg/internal/store"
)

const (
	codexRecreateDraftPrefix      = "codex_recreate_draft:"
	codexRecreateDraftFencePrefix = "codex_recreate_draft_fence:"
)

var (
	errCodexRecreateDraft     = errors.New("a Codex /quit draft may still be in this pane; inspect and clear it in Rex")
	errCodexNeutralBeforeExit = errors.New("the Codex editor was not neutral before /quit")
)

func codexRecreateDraftKeys(block string) (string, string) {
	address := "block:" + strconv.Itoa(len(block)) + ":" + block
	return codexRecreateDraftPrefix + address, codexRecreateDraftFencePrefix + address
}

func codexNeutralEmptyPrompt(screen, cwd string) bool {
	if screen == "" || cwd == "" || !strings.HasPrefix(cwd, "/") ||
		screenHasPrompt(lastLines(screen, alertLines), nil) || strings.Contains(screen, "⚠") ||
		strings.Contains(strings.ToLower(screen), "warning") {
		return false
	}
	lines := strings.Split(strings.TrimRight(screen, " \t\r\n"), "\n")
	if len(lines) < 4 || lines[len(lines)-1] != "  ← for agents · ? for shortcuts" {
		return false
	}

	statusIndex := len(lines) - 2
	wrappedTitle := false
	if strings.HasPrefix(lines[statusIndex], "  ") && !strings.HasPrefix(lines[statusIndex], "  GPT-5.5 default · ") {
		statusIndex--
		wrappedTitle = true
	}
	composerIndex := statusIndex - 2
	if composerIndex < 0 || lines[composerIndex] != "› Ask Codex to do anything" || lines[composerIndex+1] != "" {
		return false
	}

	title, hasTitle, ok := codexStatusLine(lines[statusIndex], cwd)
	if !ok {
		return false
	}
	if !hasTitle {
		return statusIndex == len(lines)-2
	}
	if !codexTitleFragment(title) {
		return false
	}
	if wrappedTitle {
		continuation := strings.TrimPrefix(lines[statusIndex+1], "  ")
		if continuation == lines[statusIndex+1] || !codexTitleFragment(continuation) ||
			utf8.RuneCountInString(title)+utf8.RuneCountInString(continuation) > 120 {
			return false
		}
	}
	return true
}

func codexStatusLine(line, cwd string) (string, bool, bool) {
	const prefix = "  GPT-5.5 default · "
	if !strings.HasPrefix(line, prefix) {
		return "", false, false
	}
	status := strings.TrimPrefix(line, prefix)
	if status == cwd {
		return "", false, true
	}
	if !strings.HasPrefix(status, cwd+" · ") {
		return "", false, false
	}
	title := strings.TrimPrefix(status, cwd+" · ")
	if title == "" {
		return "", false, false
	}
	return title, true, true
}

func codexLocationLine(line string) bool {
	_, location, ok := strings.Cut(strings.TrimSpace(line), " default · ")
	return strings.HasPrefix(line, "  ") && ok && strings.HasPrefix(location, "/")
}

func codexTitleFragment(title string) bool {
	if title == "" || strings.TrimSpace(title) != title || utf8.RuneCountInString(title) > 78 || strings.Contains(title, " · ") {
		return false
	}
	hasName := false
	for i, r := range title {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			hasName = true
			continue
		}
		if strings.ContainsRune(" .,:;?!'()/_-", r) || r == '…' && i == len(title)-len("…") {
			continue
		}
		return false
	}
	return hasName
}

func codexQuitPrompt(screen, cwd string) bool {
	if screen == "" || cwd == "" || !strings.HasPrefix(cwd, "/") ||
		screenHasPrompt(lastLines(screen, alertLines), nil) || codexQuitScreenHasAlert(screen) ||
		strings.Contains(screen, "⚠") || strings.Contains(strings.ToLower(screen), "warning") {
		return false
	}
	lines := strings.Split(strings.TrimRight(screen, " \t\r\n"), "\n")
	selected := -1
	for i, line := range lines {
		if line == "› /quit  exit Codex" {
			if selected >= 0 {
				return false
			}
			selected = i
		}
	}
	if selected < 0 || selected+4 >= len(lines) || lines[selected+1] != "" || lines[selected+2] != "› /quit" || lines[selected+3] != "" {
		return false
	}

	status := lines[selected+4]
	if title, hasTitle, ok := codexStatusLine(status, cwd); ok && hasTitle {
		if !codexTitleFragment(title) {
			return false
		}
		if selected+5 == len(lines) {
			return true
		}
		if selected+6 != len(lines) || !strings.HasPrefix(lines[selected+5], "  ") {
			return false
		}
		continuation := strings.TrimPrefix(lines[selected+5], "  ")
		return continuation != lines[selected+5] && codexTitleFragment(continuation) &&
			utf8.RuneCountInString(title)+utf8.RuneCountInString(continuation) <= 120
	}

	// Older Codex versions wrap the cwd itself and show no title in this status row.
	if !codexLocationLine(status) {
		return false
	}
	_, location, _ := strings.Cut(strings.TrimSpace(status), " default · ")
	var shown strings.Builder
	shown.WriteString(location)
	for _, line := range lines[selected+5:] {
		if !strings.HasPrefix(line, "  ") {
			return false
		}
		shown.WriteString(strings.TrimPrefix(line, "  "))
	}
	return shown.String() == cwd
}

func codexQuitScreenHasAlert(screen string) bool {
	lower := strings.ToLower(screen)
	for _, marker := range []string{
		"would you like to run the following command?", "press enter to confirm", "enter to confirm",
		"esc to cancel", "enter to select", "permission needed", "allow command?", "[y] yes",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func codexNativeUUID(value string) bool {
	if len(value) != 36 {
		return false
	}
	for i, r := range value {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if r != '-' {
				return false
			}
			continue
		}
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}

func codexStatusSessionCard(screen string) (string, int) {
	id, count := "", 0
	for _, line := range strings.Split(strings.ReplaceAll(screen, "\r", ""), "\n") {
		label := strings.Index(line, "Session:")
		if label < 0 {
			continue
		}
		count++
		id = strings.TrimSpace(strings.TrimRight(strings.TrimSpace(line[label+len("Session:"):]), "│ "))
	}
	return id, count
}

func codexStatusProbeNeutralPrompt(screen, cwd string) bool {
	return codexNeutralEmptyPrompt(screen, cwd) && !codexStatusMenuHasSelection(screen)
}

func codexStatusMenuSelected(screen, cwd, neutral string) bool {
	footer, ok := codexStatusMenuFooter(neutral, cwd)
	if !ok {
		return false
	}
	expected := []string{"", "› /status", ""}
	expected = append(expected, footer...)
	lines := codexScreenLines(screen)
	if len(lines) < len(expected)+2 {
		return false
	}
	menuStart := len(lines) - len(expected) - 2
	return codexStatusMenuRowsMatch(lines[menuStart], lines[menuStart+1]) &&
		codexHasLineSuffix(strings.Join(lines[menuStart+2:], "\n"), expected)
}

func codexStatusMenuRowsMatch(status, statusline string) bool {
	const (
		statusCommand     = "› /status"
		statuslineCommand = "  /statusline"
		statusDescription = "show current session configuration and token usage"
		statuslineDesc    = "configure which items appear in the status line"
		descriptionColumn = 15
	)
	if !codexStatusMenuCommandPrefix(status, statusCommand) ||
		!codexStatusMenuCommandPrefix(statusline, statuslineCommand) ||
		strings.Join(strings.Fields(status), " ") != statusCommand+" "+statusDescription ||
		strings.Join(strings.Fields(statusline), " ") != "/statusline "+statuslineDesc {
		return false
	}
	statusColumn := strings.Index(status, "show")
	statuslineColumn := strings.Index(statusline, "configure")
	return statusColumn >= 0 && statuslineColumn >= 0 &&
		utf8.RuneCountInString(status[:statusColumn]) == descriptionColumn &&
		utf8.RuneCountInString(statusline[:statuslineColumn]) == descriptionColumn
}

func codexStatusMenuCommandPrefix(line, command string) bool {
	if !strings.HasPrefix(line, command) || len(line) == len(command) {
		return false
	}
	r, _ := utf8.DecodeRuneInString(line[len(command):])
	return unicode.IsSpace(r)
}

func codexStatusMenuReady(screen, cwd, neutral string) bool {
	return codexStatusMenuSelected(screen, cwd, neutral) && !codexStatusActiveAlert(screen)
}

func codexStatusMenuUnexpectedSelection(screen, cwd, neutral string) bool {
	footer, ok := codexStatusMenuFooter(neutral, cwd)
	if !ok || codexStatusMenuSelected(screen, cwd, neutral) {
		return false
	}
	lines := codexScreenLines(screen)
	menuStart := len(lines) - len(footer) - 5
	if menuStart < 0 || !codexHasLineSuffix(screen, footer) {
		return false
	}
	menu := lines[menuStart : menuStart+5]
	return strings.HasPrefix(menu[0], "› /") && strings.HasPrefix(menu[1], "  /") && menu[2] == "" &&
		strings.HasPrefix(menu[3], "› /") && menu[4] == ""
}

func codexStatusMenuHasSelection(screen string) bool {
	for _, line := range codexScreenLines(screen) {
		if strings.HasPrefix(line, "› ") && strings.HasPrefix(strings.TrimPrefix(line, "› "), "/") {
			return true
		}
	}
	return false
}

func codexStatusMenuFooter(neutral, cwd string) ([]string, bool) {
	if !codexStatusProbeNeutralPrompt(neutral, cwd) {
		return nil, false
	}
	lines := codexScreenLines(neutral)
	statusIndex := len(lines) - 2
	if statusIndex < 0 || !strings.HasPrefix(lines[statusIndex], "  GPT-5.5 default · ") {
		statusIndex--
	}
	if statusIndex < 0 || !strings.HasPrefix(lines[statusIndex], "  GPT-5.5 default · ") {
		return nil, false
	}
	return append([]string(nil), lines[statusIndex:len(lines)-1]...), true
}

func codexNeutralComposerAtBottom(screen, cwd, neutral string) bool {
	if !codexNeutralEmptyPrompt(neutral, cwd) {
		return false
	}
	lines := codexScreenLines(neutral)
	statusIndex := len(lines) - 2
	if statusIndex < 0 || !strings.HasPrefix(lines[statusIndex], "  GPT-5.5 default · ") {
		statusIndex--
	}
	composerIndex := statusIndex - 2
	return composerIndex >= 0 && codexHasLineSuffix(screen, lines[composerIndex:])
}

func codexScreenLines(screen string) []string {
	return strings.Split(strings.TrimRight(strings.ReplaceAll(screen, "\r", ""), " \t\n"), "\n")
}

func codexHasLineSuffix(screen string, suffix []string) bool {
	lines := codexScreenLines(screen)
	if len(lines) < len(suffix) {
		return false
	}
	for i, want := range suffix {
		if lines[len(lines)-len(suffix)+i] != want {
			return false
		}
	}
	return true
}

func codexStatusActiveAlert(screen string) bool {
	tail := strings.Join(lastLines(screen, 12), "\n")
	lower := strings.ToLower(tail)
	return strings.Contains(tail, "⚠") || strings.Contains(lower, "warning") ||
		strings.Contains(lower, "press any key") || strings.Contains(lower, "esc to close") ||
		codexQuitScreenHasAlert(tail)
}

func codexStatusScreenHasControl(screen string) bool {
	return codexStatusActiveAlert(screen)
}

func codexStatusResultReady(screen, nativeID, cwd string) bool {
	id, cards := codexStatusSessionCard(screen)
	return cards == 1 && id == nativeID && codexNativeUUID(id) &&
		codexNeutralEmptyPrompt(screen, cwd) && !codexStatusScreenHasControl(screen)
}

func codexRecreateReadyState(state string) bool {
	return state == "idle" || state == "done"
}

func (d *daemon) checkCodexRecreateIdle(ctx context.Context, op recreateOperation) error {
	pane, err := d.st.Pane(ctx, op.PaneID)
	if err != nil || pane.Host != op.Host || pane.Source != store.SourceHook || !codexRecreateReadyState(pane.State) {
		return errors.New("hook-verified Codex idle pane changed")
	}
	ready, _, err := d.reg.Ready(ctx, op.PaneID, d.now())
	if err != nil || !ready {
		return errors.New("the Codex process is no longer safely idle")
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

func (d *daemon) codexRecreateExecutable(ctx context.Context, op recreateOperation) (string, error) {
	managed, err := d.managedCodexLaunch()
	if err != nil || op.Version != managedCodexProvenanceVersion || managed.Fingerprint() != op.LauncherFingerprint ||
		!managed.MatchesTranscript(op.NativeID, op.Transcript) ||
		!d.recreatePaneRetained(ctx, store.Pane{Host: op.Host, Session: op.Session, Block: op.Block}, op) {
		return "", errors.New("the Codex managed launch or pinned profile changed")
	}
	return managed.Executable, nil
}

func (d *daemon) codexRecreateDraft(ctx context.Context, block string) (string, string, bool, error) {
	key, fence := codexRecreateDraftKeys(block)
	text, found, err := d.st.Get(ctx, key)
	if err != nil {
		return key, fence, false, err
	}
	backup, fenced, err := d.st.Get(ctx, fence)
	if err != nil || found && fenced && text != backup {
		return key, fence, true, errCodexRecreateDraft
	}
	if !found && fenced {
		text, found = backup, true
	}
	return key, fence, found, nil
}

// Called under the stable Rex-block input lock. The independent fence survives
// operation expiry or recovery after a Paste whose reply was lost.
func (d *daemon) checkCodexRecreateDraft(ctx context.Context, session, block string) error {
	key, fence, found, err := d.codexRecreateDraft(ctx, block)
	if err != nil {
		return errCodexRecreateDraft
	}
	if !found {
		return nil
	}
	text, ok, err := d.st.Get(ctx, key)
	if err != nil || !ok {
		text, ok, err = d.st.Get(ctx, fence)
	}
	if err != nil || !ok {
		return errCodexRecreateDraft
	}
	var op recreateOperation
	if json.Unmarshal([]byte(text), &op) != nil || !op.validIdentity() || op.Runtime != agents.Codex ||
		op.Phase != recreateExitSent || op.Block != block {
		return errCodexRecreateDraft
	}
	proc, err := d.rx.Process(ctx, session, block)
	if err != nil {
		return errCodexRecreateDraft
	}
	if !recreateExitConfirmed(proc, op.PID) {
		current := op
		current.Session = session
		if d.checkRecreateTarget(ctx, current) != nil {
			return errCodexRecreateDraft
		}
		pane := store.Pane{Session: session, Block: block}
		if _, err := d.captureStableRecreatePrompt(ctx, pane, func(screen string) bool {
			return codexNeutralEmptyPrompt(screen, op.CWD)
		}); err != nil || d.checkRecreateTarget(ctx, current) != nil {
			return errCodexRecreateDraft
		}
	}
	if err := d.st.Delete(ctx, key); err != nil {
		return errCodexRecreateDraft
	}
	if err := d.st.Delete(ctx, fence); err != nil {
		return errCodexRecreateDraft
	}
	return nil
}

func (d *daemon) triggerCodexRecreateExit(ctx context.Context, op recreateOperation, pane store.Pane, check func() error) error {
	body, err := json.Marshal(op)
	if err != nil {
		return err
	}
	intent := string(body)
	draftKey, draftFence := codexRecreateDraftKeys(op.Block)
	matches := func(key string) bool {
		value, found, err := d.st.Get(ctx, key)
		return err == nil && found && value == intent
	}
	if err := check(); err != nil {
		return err
	}
	executable, err := d.codexRecreateExecutable(ctx, op)
	if err != nil {
		return err
	}
	if !d.now().Before(op.ExpiresAt) || !matches(recreateOperationKey(op.ThreadID)) {
		return errors.New("the durable Codex exit intent changed")
	}
	if d.paused.Load() || !d.now().Before(op.ExpiresAt) {
		return errors.New("typing paused or the Codex exit intent expired")
	}
	if _, err := d.captureStableRecreatePrompt(ctx, pane, func(screen string) bool {
		return codexNeutralEmptyPrompt(screen, op.CWD)
	}); err != nil {
		return errCodexNeutralBeforeExit
	}
	if err := d.st.Set(ctx, draftKey, intent); err != nil {
		return err
	}
	if err := d.st.Set(ctx, draftFence, intent); err != nil {
		return err
	}
	if !matches(draftKey) || !matches(draftFence) || !matches(recreateOperationKey(op.ThreadID)) ||
		!d.now().Before(op.ExpiresAt) || d.paused.Load() {
		return errors.New("the durable Codex exit intent changed")
	}
	if err := d.checkRecreateForeground(ctx, op, executable); err != nil {
		return err
	}
	if err := d.ownerCheck(ctx); err != nil {
		return err
	}
	if err := d.rx.Paste(ctx, pane.Session, pane.Block, "/quit"); err != nil {
		return err
	}
	if !sleepCtx(ctx, d.cfg.Input(agents.Codex).PasteEnterDelay.Duration) {
		return ctx.Err()
	}
	if err := check(); err != nil {
		return err
	}
	executable, err = d.codexRecreateExecutable(ctx, op)
	if err != nil {
		return err
	}
	if !matches(draftKey) || !matches(draftFence) || !matches(recreateOperationKey(op.ThreadID)) ||
		!d.now().Before(op.ExpiresAt) || d.paused.Load() {
		return errors.New("the durable Codex exit intent changed")
	}
	if _, err := d.captureStableRecreatePrompt(ctx, pane, func(screen string) bool { return codexQuitPrompt(screen, op.CWD) }); err != nil {
		return err
	}
	if !matches(draftKey) || !matches(draftFence) || !matches(recreateOperationKey(op.ThreadID)) ||
		!d.now().Before(op.ExpiresAt) || d.paused.Load() {
		return errors.New("the durable Codex exit intent changed")
	}
	if err := d.checkRecreateForeground(ctx, op, executable); err != nil {
		return err
	}
	if err := d.ownerCheck(ctx); err != nil {
		return err
	}
	return d.rx.SendKeys(ctx, pane.Session, pane.Block, "enter")
}
