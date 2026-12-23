package daemon

import (
	"context"
	"errors"
	"time"

	"rex-tg/internal/agents"
	"rex-tg/internal/agents/codex"
	"rex-tg/internal/registry"
	"rex-tg/internal/rex"
	"rex-tg/internal/store"
)

const codexStatusMenuWait = 3 * time.Second
const codexStatusCardWait = 5 * time.Second

// tryCodexStatusRecreateResume waits for an exact cold replacement to reach a
// neutral editor, then spends at most one literal /status command as identity
// proof. started is true once the non-retryable Paste has been attempted.
func (d *daemon) tryCodexStatusRecreateResume(ctx context.Context, op recreateOperation) (started, adopted bool) {
	ready, pane, launch, err := d.codexStatusResumeReady(ctx, op)
	if err != nil {
		d.log.Warn("recreate: Codex status adoption refused", "thread", op.ThreadID, "err", err)
		return true, false
	}
	if !ready {
		return false, false
	}
	unlock, err := d.beginPaneInput(ctx, op.Session, op.NewBlock)
	if err != nil {
		d.log.Warn("recreate: Codex status input locked", "thread", op.ThreadID, "err", err)
		return true, false
	}
	defer unlock()

	checkTarget := func() (rex.Process, error) {
		return d.checkCodexStatusResumeTarget(ctx, op, launch, pane)
	}
	if _, err := checkTarget(); err != nil {
		return false, false // wait for a hook or a trustworthy idle status; send nothing
	}
	before, err := d.captureStableRecreatePrompt(ctx, pane, func(screen string) bool {
		return codexStatusProbeNeutralPrompt(screen, op.CWD)
	})
	if err != nil {
		return false, false // unknown screen: wait without sending input
	}
	if _, cards := codexStatusSessionCard(before); cards != 0 {
		d.log.Warn("recreate: Codex status card was already present", "thread", op.ThreadID)
		return true, false
	}
	if _, err := checkTarget(); err != nil {
		return false, false
	}
	if !d.codexRecreateTopicPresent(ctx, op) {
		return true, false
	}
	fresh, err := d.rx.Capture(ctx, op.Session, op.NewBlock)
	if err != nil || fresh != before || !codexStatusProbeNeutralPrompt(fresh, op.CWD) {
		return false, false // no input was sent; wait for a fresh exact neutral composer
	}
	if err := d.ownerCheck(ctx); err != nil {
		return true, false // revoked: no input, and never retry it as this owner
	}
	if err := d.rx.Paste(ctx, op.Session, op.NewBlock, "/status"); err != nil {
		d.log.Warn("recreate: Codex status Paste outcome unknown; not retrying", "thread", op.ThreadID, "err", err)
		return true, false
	}
	if !sleepCtx(ctx, d.cfg.Input(agents.Codex).PasteEnterDelay.Duration) {
		return true, false
	}

	menuDeadline := time.Now().Add(codexStatusMenuWait)
	var menu string
	for time.Now().Before(menuDeadline) && ctx.Err() == nil {
		if _, err := checkTarget(); err != nil {
			d.log.Warn("recreate: Codex status target changed before Enter", "thread", op.ThreadID, "err", err)
			return true, false
		}
		menu, err = d.rx.Capture(ctx, op.Session, op.NewBlock)
		if err != nil {
			d.log.Warn("recreate: Codex status menu capture failed; not retrying", "thread", op.ThreadID, "err", err)
			return true, false
		}
		neutralAtBottom := codexNeutralComposerAtBottom(menu, op.CWD, before)
		if !neutralAtBottom && codexStatusActiveAlert(menu) {
			d.log.Warn("recreate: Codex status alert is active; not selecting a command", "thread", op.ThreadID)
			return true, false
		}
		if codexStatusMenuReady(menu, op.CWD, before) {
			break
		}
		if !neutralAtBottom && codexStatusMenuUnexpectedSelection(menu, op.CWD, before) {
			d.log.Warn("recreate: Codex status did not select the exact native command", "thread", op.ThreadID)
			return true, false
		}
		if !sleepCtx(ctx, 25*time.Millisecond) {
			return true, false
		}
	}
	if ctx.Err() != nil || !codexStatusMenuReady(menu, op.CWD, before) {
		d.log.Warn("recreate: Codex status menu was not verified; not retrying", "thread", op.ThreadID)
		return true, false
	}
	if _, err := checkTarget(); err != nil || !d.codexRecreateTopicPresent(ctx, op) {
		d.log.Warn("recreate: Codex status target or topic changed before Enter", "thread", op.ThreadID, "err", err)
		return true, false
	}
	menu, err = d.rx.Capture(ctx, op.Session, op.NewBlock)
	if err != nil || !codexStatusMenuReady(menu, op.CWD, before) {
		d.log.Warn("recreate: Codex status selection changed before Enter; not retrying", "thread", op.ThreadID, "err", err)
		return true, false
	}
	if _, err := checkTarget(); err != nil {
		d.log.Warn("recreate: Codex status target changed before Enter", "thread", op.ThreadID, "err", err)
		return true, false
	}
	if err := d.ownerCheck(ctx); err != nil {
		return true, false
	}
	if err := d.rx.SendKeys(ctx, op.Session, op.NewBlock, "enter"); err != nil {
		d.log.Warn("recreate: Codex status Enter outcome unknown; not retrying", "thread", op.ThreadID, "err", err)
		return true, false
	}

	cardDeadline := time.Now().Add(codexStatusCardWait)
	var result string
	for time.Now().Before(cardDeadline) && ctx.Err() == nil {
		if _, err := checkTarget(); err != nil {
			d.log.Warn("recreate: Codex status target changed while reading its result", "thread", op.ThreadID, "err", err)
			return true, false
		}
		result, err = d.rx.Capture(ctx, op.Session, op.NewBlock)
		if err != nil {
			d.log.Warn("recreate: Codex status result capture failed; not retrying", "thread", op.ThreadID, "err", err)
			return true, false
		}
		id, cards := codexStatusSessionCard(result)
		if cards > 1 || cards == 1 && id != op.NativeID {
			d.log.Warn("recreate: Codex status card was duplicate or named a different session", "thread", op.ThreadID)
			return true, false
		}
		if cards == 1 && codexStatusScreenHasControl(result) {
			d.log.Warn("recreate: Codex status result contains an unexpected control", "thread", op.ThreadID)
			return true, false
		}
		if codexStatusResultReady(result, op.NativeID, op.CWD) {
			break
		}
		if cards == 0 && codexStatusScreenHasControl(result) {
			d.log.Warn("recreate: Codex status result contains an unexpected control", "thread", op.ThreadID)
			return true, false
		}
		if !sleepCtx(ctx, 25*time.Millisecond) {
			return true, false
		}
	}
	if ctx.Err() != nil || !codexStatusResultReady(result, op.NativeID, op.CWD) {
		d.log.Warn("recreate: Codex status did not produce one fresh exact Session card and neutral editor", "thread", op.ThreadID)
		return true, false
	}
	if _, err := d.captureStableRecreatePrompt(ctx, pane, func(screen string) bool {
		return codexStatusResultReady(screen, op.NativeID, op.CWD)
	}); err != nil {
		d.log.Warn("recreate: Codex status card or neutral editor was not stable", "thread", op.ThreadID, "err", err)
		return true, false
	}
	if _, err := checkTarget(); err != nil {
		d.log.Warn("recreate: Codex status target changed before explicit adoption", "thread", op.ThreadID, "err", err)
		return true, false
	}

	proof := registry.VerifiedCodexStatus{
		ConversationID: op.ConversationID, NativeID: op.NativeID, Transcript: op.Transcript, CWD: op.CWD,
	}
	done := make(chan error, 1)
	var accepted bool
	d.regq.push(regJob{run: func(ctx context.Context) ([]registry.Change, error) {
		changes, ok, err := d.reg.AdoptVerifiedCodexStatus(ctx, proof)
		accepted = ok
		return changes, err
	}, done: done})
	select {
	case err := <-done:
		if err != nil || !accepted {
			d.log.Warn("recreate: explicit Codex status adoption was rejected", "thread", op.ThreadID, "err", err)
			return true, false
		}
	case <-ctx.Done():
		return true, false
	}
	if !d.recreateResumeConfirmed(ctx, op) {
		d.log.Warn("recreate: Codex status adoption did not satisfy the exact resume fence", "thread", op.ThreadID)
		return true, false
	}
	return true, true
}

func (d *daemon) codexStatusResumeReady(ctx context.Context, op recreateOperation) (bool, store.Pane, codex.ManagedLaunch, error) {
	if op.Runtime != agents.Codex || op.Phase != recreateLaunchIssued || op.NewBlock == "" || op.NewWindow == "" ||
		op.NewBlock == op.Block || !codexNativeUUID(op.NativeID) {
		return false, store.Pane{}, codex.ManagedLaunch{}, errors.New("invalid exact Codex launch identity")
	}
	saved, found, err := d.loadRecreateOperation(op.ThreadID)
	if err != nil || !found || saved.Phase != op.Phase || saved.Version != op.Version || saved.ThreadID != op.ThreadID ||
		saved.ChatID != op.ChatID || saved.MessageThreadID != op.MessageThreadID || saved.ConversationID != op.ConversationID ||
		saved.PaneID != op.PaneID || saved.Host != op.Host || saved.Session != op.Session || saved.Block != op.Block ||
		saved.PID != op.PID || saved.ProcessName != op.ProcessName || saved.Runtime != op.Runtime || saved.NewWindow != op.NewWindow ||
		saved.NewBlock != op.NewBlock || saved.NativeID != op.NativeID || saved.Transcript != op.Transcript || saved.CWD != op.CWD ||
		saved.LauncherFingerprint != op.LauncherFingerprint {
		return false, store.Pane{}, codex.ManagedLaunch{}, errors.New("durable Codex launch record changed")
	}
	launch, pin, ok := d.managedCodexResumePin(ctx, op)
	if !ok {
		return false, store.Pane{}, codex.ManagedLaunch{}, nil
	}
	if pin.PID == op.PID || !launch.MatchesTranscript(op.NativeID, op.Transcript) ||
		verifyRecreateTranscript(store.Conversation{Runtime: agents.Codex, NativeID: op.NativeID, Transcript: op.Transcript, CWD: op.CWD}, codex.New()) != nil {
		return false, store.Pane{}, codex.ManagedLaunch{}, errors.New("the Codex profile or transcript identity changed")
	}
	thread, conv, current, err := d.st.CurrentTopicConversation(ctx, op.ThreadID, op.ConversationID)
	if err != nil || !current || thread.Status != store.ThreadOffline || thread.ChatID != op.ChatID ||
		thread.MessageThreadID != op.MessageThreadID || conv.Runtime != agents.Codex || conv.NativeID != op.NativeID ||
		conv.Transcript != op.Transcript || conv.CWD != op.CWD {
		return false, store.Pane{}, codex.ManagedLaunch{}, errors.New("original Codex topic binding changed")
	}
	oldPane, err := d.st.Pane(ctx, op.PaneID)
	if err != nil || oldPane.ID != op.PaneID || oldPane.Host != op.Host || oldPane.Session != op.Session ||
		oldPane.Block != op.Block || oldPane.ConversationID != 0 || oldPane.LastConversationID != op.ConversationID ||
		!oldPane.GoneAt.IsZero() {
		return false, store.Pane{}, codex.ManagedLaunch{}, errors.New("original Codex pane is no longer the exact offline target")
	}
	pane, found, err := d.st.PaneByBlock(ctx, op.Host, op.NewBlock)
	if err != nil {
		return false, store.Pane{}, codex.ManagedLaunch{}, err
	}
	if !found {
		return false, store.Pane{}, codex.ManagedLaunch{}, nil
	}
	if pane.ID == op.PaneID || pane.Host != op.Host || pane.Session != op.Session || pane.Block != op.NewBlock ||
		!pane.GoneAt.IsZero() || pane.ConversationID != 0 || pane.LastConversationID != 0 || pane.Source != "" {
		return false, store.Pane{}, codex.ManagedLaunch{}, errors.New("replacement pane is not a new unattached Rex block")
	}
	return true, pane, launch, nil
}

func (d *daemon) checkCodexStatusResumeTarget(ctx context.Context, op recreateOperation, launch codex.ManagedLaunch, pane store.Pane) (rex.Process, error) {
	if d.paused.Load() || ctx.Err() != nil {
		return rex.Process{}, errors.New("typing paused or operation canceled")
	}
	saved, found, err := d.loadRecreateOperation(op.ThreadID)
	if err != nil || !found || saved.Phase != recreateLaunchIssued || saved.NewWindow != op.NewWindow ||
		saved.NewBlock != op.NewBlock || saved.ConversationID != op.ConversationID || saved.LauncherFingerprint != op.LauncherFingerprint {
		return rex.Process{}, errors.New("durable Codex launch record changed")
	}
	thread, conv, current, err := d.st.CurrentTopicConversation(ctx, op.ThreadID, op.ConversationID)
	if err != nil || !current || thread.Status != store.ThreadOffline || thread.ChatID != op.ChatID ||
		thread.MessageThreadID != op.MessageThreadID || conv.NativeID != op.NativeID || conv.Transcript != op.Transcript || conv.CWD != op.CWD {
		return rex.Process{}, errors.New("original Codex topic binding changed")
	}
	oldPane, err := d.st.Pane(ctx, op.PaneID)
	if err != nil || oldPane.ConversationID != 0 || oldPane.LastConversationID != op.ConversationID || oldPane.Block != op.Block ||
		oldPane.Session != op.Session || oldPane.Host != op.Host || !oldPane.GoneAt.IsZero() {
		return rex.Process{}, errors.New("original Codex pane binding changed")
	}
	currentPane, found, err := d.st.PaneByBlock(ctx, op.Host, op.NewBlock)
	if err != nil || !found || currentPane.ID != pane.ID || currentPane.Session != op.Session || currentPane.ConversationID != 0 ||
		currentPane.LastConversationID != 0 || currentPane.Source != "" || !currentPane.GoneAt.IsZero() {
		return rex.Process{}, errors.New("replacement Codex pane binding changed")
	}
	currentLaunch, pin, ok := d.managedCodexResumePin(ctx, op)
	if !ok || currentLaunch.Fingerprint() != launch.Fingerprint() || pin.PID <= 0 || pin.PID == op.PID {
		return rex.Process{}, errors.New("managed Codex replacement pin changed")
	}
	proc, err := d.rx.Process(ctx, op.Session, op.NewBlock)
	runtime, isAgent := registry.Detect(d.rules, proc.Foreground)
	if err != nil || !isAgent || runtime != agents.Codex || !registry.AgentInFront(proc, pin.PID, proc.Foreground.Name) ||
		proc.Foreground.PID != pin.PID || proc.Foreground.CWD != op.CWD || !proc.DirectExecutable(pin.PID, launch.Executable) {
		return rex.Process{}, errors.New("the Codex replacement is not the pinned executable and CWD")
	}
	if !launch.MatchesTranscript(op.NativeID, op.Transcript) || verifyRecreateTranscript(store.Conversation{
		Runtime: agents.Codex, NativeID: op.NativeID, Transcript: op.Transcript, CWD: op.CWD,
	}, codex.New()) != nil {
		return rex.Process{}, errors.New("the Codex profile or transcript identity changed")
	}
	statusAPI, ok := d.rx.(interface {
		ProgramStatus(context.Context, string, string) ([]rex.StatusRecord, error)
	})
	if !ok {
		return rex.Process{}, errors.New("cannot verify the Codex replacement's idle state in Rex")
	}
	statuses, err := statusAPI.ProgramStatus(ctx, op.Session, op.NewBlock)
	if err != nil {
		return rex.Process{}, err
	}
	owned, idle := 0, false
	for _, status := range statuses {
		if status.Owner == nil || status.Owner.PID != pin.PID {
			continue
		}
		owned++
		idle = status.State == "idle"
	}
	if owned != 1 || !idle {
		return rex.Process{}, errors.New("the Codex replacement has no exact idle process status")
	}
	queued, err := d.st.QueuedInbound(ctx, op.ThreadID)
	if err != nil || len(queued) != 0 {
		return rex.Process{}, errors.New("a message is waiting for the Codex topic")
	}
	alerts, err := d.st.OpenAlerts(ctx, op.ThreadID)
	if err != nil || len(alerts) != 0 {
		return rex.Process{}, errors.New("an alert is open for the Codex topic")
	}
	return proc, nil
}

func (d *daemon) codexRecreateTopicPresent(ctx context.Context, op recreateOperation) bool {
	thread, conv, current, err := d.st.CurrentTopicConversation(ctx, op.ThreadID, op.ConversationID)
	return err == nil && current && thread.Status == store.ThreadOffline && thread.ChatID == op.ChatID &&
		thread.MessageThreadID == op.MessageThreadID && conv.NativeID == op.NativeID &&
		conv.Transcript == op.Transcript && conv.CWD == op.CWD && d.checkTopic(thread) == topicCheckPresent
}
