package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"

	"rex-tg/internal/registry"
	"rex-tg/internal/rex"
	"rex-tg/internal/store"
	"rex-tg/internal/telegram"
)

const typingUnknownNotice = "⚠️ Your message may be in the input box without Enter. Check with /screen."

// botCommands is the menu registered with setMyCommands. Telegram cannot
// show a different menu per topic, so it holds both sets.
var botCommands = []telegram.BotCommand{
	{Command: "attach", Description: "Attach an available agent to this topic"},
	{Command: "rt", Description: "Open the rex-tg control panel"},
	{Command: "rekey", Description: "New key for the keyboard buttons"},
	{Command: "status", Description: "Daemon health"},
	{Command: "info", Description: "Topic: session, pane, and state"},
	{Command: "last", Description: "Topic: post the newest answer held from the Mac"},
	{Command: "recreate", Description: "Topic: restart an idle managed agent in a new tab"},
	{Command: "destroy", Description: "Topic: delete this Telegram topic and leave the Rex pane open"},
	{Command: "bookmark", Description: "Save the message you are replying to"},
	{Command: "b", Description: "Shortcut: save the message you are replying to"},
	{Command: "bookmarks", Description: "Open saved messages"},
	{Command: "approve", Description: "Topic: answer the open prompt with yes"},
	{Command: "deny", Description: "Topic: answer the open prompt with no"},
	{Command: "esc", Description: "Topic: press Escape"},
	{Command: "force", Description: "Topic: type text now"},
	{Command: "mute", Description: "Topic: answers without sound"},
	{Command: "unmute", Description: "Topic: answers with sound"},
	{Command: "rename", Description: "Topic: rename this topic and its tab"},
	{Command: "unlink", Description: "Topic: stop mirroring this session"},
	{Command: "help", Description: "List the commands"},
}

// setCommands registers the command menu for the default scope and, once
// paired, for the owner's chat. Telegram shows a chat's own list first, so
// this also hides an older list that another program set for all private
// chats (found live: the menu showed old commands).
func (d *daemon) setCommands(ctx context.Context, tg *telegram.Client) {
	if err := tg.SetMyCommands(ctx, botCommands, nil); err != nil {
		d.log.Warn("setMyCommands", "result", telegram.Classify(err).String())
		if telegram.IsRateLimited(err) {
			return // optional menu: do not delay startup or try the second scope
		}
	}
	if d.ownerChat == 0 {
		return
	}
	scope := &telegram.BotCommandScope{Type: "chat", ChatID: d.ownerChat}
	if err := tg.SetMyCommands(ctx, botCommands, scope); err != nil {
		d.log.Warn("setMyCommands for the owner's chat", "err", err)
	}
}

// BotCommands returns a copy of the command menu that the daemon registers.
func BotCommands() []telegram.BotCommand {
	return append([]telegram.BotCommand(nil), botCommands...)
}

// startup does the steps of design section 3 that come before the loops.
func (d *daemon) startup(ctx context.Context) error {
	d.ownerUser = d.kvInt("owner_user_id")
	d.ownerChat = d.kvInt("owner_chat_id")
	d.ownerEpoch.Store(d.kvInt(ownerEpochKV))
	// Materialize a pre-upgrade missing epoch as 0 so producer inserts
	// can condition on it atomically; insert-if-absent cannot regress
	// an epoch a concurrent unpair already bumped. A corrupt epoch is
	// repaired to 1 (no daemon that cached it as 0 matches), and a
	// materialization failure stops startup rather than silently
	// refusing every queued producer.
	if epochText, ok, err := d.st.Get(ctx, ownerEpochKV); err != nil {
		return fmt.Errorf("daemon: read owner epoch: %w", err)
	} else if !ok {
		if _, err := d.st.InsertKey(ctx, ownerEpochKV, "0"); err != nil {
			return fmt.Errorf("daemon: materialize owner epoch: %w", err)
		}
	} else if n, perr := strconv.ParseInt(epochText, 10, 64); perr != nil || n < 0 {
		if err := d.st.Set(ctx, ownerEpochKV, "1"); err != nil {
			return fmt.Errorf("daemon: repair owner epoch: %w", err)
		}
		d.ownerEpoch.Store(1)
	}
	d.kb.ownerChat.Store(d.ownerChat)
	if v, ok, _ := d.st.Get(ctx, "paused"); ok && v == "1" {
		d.paused.Store(true)
	}
	d.pruneKnownTypes(ctx) // an update may have taught the adapters a type
	if err := d.recoverRecreateOperations(ctx); err != nil {
		return fmt.Errorf("daemon: recover recreate operations: %w", err)
	}
	d.loadPending(ctx) // control commands queued before the stop
	d.restoreHold(ctx) // a long Telegram wait that is still on: post nothing until it ends
	if p := d.cfg.MiniAppProblem(); p != "" {
		d.log.Error("mini app: off", "reason", p) // rex-tg doctor shows it too
	}

	if err := d.snd.Recover(ctx); err != nil {
		return fmt.Errorf("daemon: recover sender: %w", err)
	}
	typing, err := d.st.RecoverTyping(ctx, d.now())
	if err != nil {
		return fmt.Errorf("daemon: recover typing: %w", err)
	}
	for _, in := range typing {
		d.dropWaitNotice(in.UpdateID)
		if in.ThreadID != 0 {
			d.notice(in.ThreadID, fmt.Sprintf("typing-unknown:%d", in.UpdateID), typingUnknownNotice)
		}
	}

	if err := d.recoverMediaWork(ctx); err != nil {
		return err
	}
	if err := d.st.RecoverAutomationRuns(ctx); err != nil {
		return fmt.Errorf("recover automation runs: %w", err)
	}
	if err := d.getMe(ctx); err != nil {
		return err
	}
	d.initKeyboard(ctx) // owner and key from one snapshot; also refreshes the cached owner
	d.setCommands(ctx, d.tg)
	d.showKeyboard(ctx)

	threads, err := d.st.Threads(ctx)
	if err != nil {
		return fmt.Errorf("daemon: list topics: %w", err)
	}
	for _, th := range threads {
		if th.Status == store.ThreadClosed {
			continue
		}
		d.dirty[th.ID] = true
		// An alert without a Telegram message was cut off by a crash.
		if als, err := d.st.OpenAlerts(ctx, th.ID); err == nil {
			for _, a := range als {
				if a.TGMessageID == 0 {
					_ = d.st.SetAlertState(ctx, a.ID, store.AlertGone)
					_ = d.st.Delete(ctx, alertHeadKey(a.ID))
				}
			}
		}
		if th.Status != store.ThreadLive {
			continue
		}
		d.tracker(th)
		conv, err := d.st.Conversation(ctx, th.CurrentConversationID)
		if err != nil {
			d.log.Warn("restore topic", "thread", th.ID, "err", err)
			continue
		}
		if err := d.startTailer(conv, th.ID, registry.TailStart{}); err != nil {
			d.log.Warn("restore tailer", "thread", th.ID, "err", err)
		}
	}
	return nil
}

// getMe checks the token, saves the bot's user name, and warns when topics
// are off. It retries on network errors.
func (d *daemon) getMe(ctx context.Context) error {
	var out outage
	var networkWatch networkRetryWatch
	defer networkWatch.stop()
	for {
		attemptCtx := ctx
		if out.fails > 0 {
			attemptCtx = telegram.WithRetry(ctx)
		}
		me, err := d.tg.GetMe(attemptCtx)
		if err == nil {
			networkWatch.stop()
			if down, tries, ok := out.recovered(d.now()); ok {
				d.log.Info("Telegram reachable again", "down", down.Round(time.Second), "failed_tries", tries)
			}
			d.botUser = me.Username
			if e := d.st.Set(ctx, "bot_username", me.Username); e != nil {
				d.log.Warn("save bot username", "err", e)
			}
			if !me.HasTopicsEnabled {
				d.log.Warn("the bot has no topics in private chats; turn on Threaded Mode in BotFather")
			}
			return nil
		}
		var ae *telegram.APIError
		if errors.As(err, &ae) && (ae.Code == 401 || ae.Code == 404) {
			return fmt.Errorf("daemon: getMe: %w", err)
		}
		wait := out.fail(d.now(), err)
		if networkRetryOnly(err) {
			networkWatch.start(ctx)
		} else {
			networkWatch.stop()
		}
		if out.fails == 1 {
			d.log.Warn("getMe failed; retrying", "err", err)
		} else {
			d.log.Debug("getMe failed; retrying", "err", err, "tries", out.fails)
		}
		if !waitRetry(ctx, wait, err, networkWatch.changes) {
			return ctx.Err()
		}
	}
}

// pollLoop reads updates with getUpdates and waits for the core to store each
// batch before it asks for the next one.
func (d *daemon) pollLoop(ctx context.Context) {
	offset := d.kvInt("tg_offset")
	var out outage
	var networkWatch networkRetryWatch
	defer networkWatch.stop()
	allowed := []string{"message", "edited_message", "callback_query"}
	for ctx.Err() == nil {
		started := d.now()
		attemptCtx := ctx
		if out.fails > 0 {
			attemptCtx = telegram.WithRetry(ctx)
		}
		ups, err := d.tg.GetUpdates(attemptCtx, offset, max(1, int(d.timing.LongPoll/time.Second)), allowed)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if telegram.Classify(err) == telegram.ClassConflict {
				d.emit(evFatal{errors.New("daemon: another program polls with the same bot token (409 Conflict)")})
				return
			}
			wait := out.fail(d.now(), err)
			if networkRetryOnly(err) {
				networkWatch.start(ctx)
			} else {
				networkWatch.stop()
			}
			if out.fails == 1 {
				d.log.Warn("getUpdates failed", "err", err)
			} else {
				d.log.Debug("getUpdates failed", "err", err, "tries", out.fails)
			}
			if !waitRetry(ctx, wait, err, networkWatch.changes) {
				return
			}
			continue
		}
		networkWatch.stop()
		if down, tries, ok := out.recovered(d.now()); ok {
			d.log.Info("Telegram reachable again", "down", down.Round(time.Second), "failed_tries", tries)
		}
		if len(ups) == 0 {
			d.markPolled(started)
			continue
		}
		done := make(chan struct{})
		var next int64
		d.emit(evUpdates{ups: ups, next: &next, done: done})
		select {
		case <-done:
		case <-ctx.Done():
			return
		}
		if next > ups[len(ups)-1].UpdateID {
			d.markPolled(started) // the whole batch is stored
		}
		if next > offset {
			offset = next
		} else if !sleepCtx(ctx, time.Second) { // nothing was stored; try again later
			return
		}
	}
}

// markPolled notes that a getUpdates call that started at started has
// finished and its updates are stored: every message sent before that time
// has its number noted (seen_message). The sender's check of a part with an
// unknown outcome waits for this (sender.Options.PolledSince).
func (d *daemon) markPolled(started time.Time) {
	d.polled.Store(started.UnixNano())
}

// Pauses between failed Telegram calls. Network retries start fast because
// routes often return within seconds, then back off to avoid polling hard
// throughout a prolonged outage. After an API answer, Telegram is reachable
// and gets more time; a 429 still honors retry_after.
const (
	netRetryBase = 500 * time.Millisecond
	netRetryCap  = time.Minute
	apiRetryBase = time.Second
	apiRetryCap  = 30 * time.Second
)

// retryDelay returns the pause before try number fails+1, given that the
// last `fails` calls (fails >= 1) in a row failed with err. A 429 waits at
// least its retry_after.
func retryDelay(err error, fails int) time.Duration {
	n := min(max(fails-1, 0), 10)
	switch telegram.Classify(err) {
	case telegram.ClassNotSent, telegram.ClassUnknownOutcome:
		var ae *telegram.APIError
		if !errors.As(err, &ae) { // a 5xx answer is an API error too
			return min(netRetryBase<<n, netRetryCap)
		}
	}
	d := min(apiRetryBase<<n, apiRetryCap)
	var ae *telegram.APIError
	if errors.As(err, &ae) && ae.RetryAfter > d {
		d = ae.RetryAfter
	}
	return d
}

// outage tracks a run of failed calls to Telegram, to log it once when it
// starts and once when it ends.
type outage struct {
	fails int
	since time.Time
}

// fail records a failure and returns the pause before the next try.
func (o *outage) fail(now time.Time, err error) time.Duration {
	if o.fails == 0 {
		o.since = now
	}
	o.fails++
	return retryDelay(err, o.fails)
}

// recovered reports the length and the failed tries of the outage that just
// ended, and resets it. ok is false when there was none.
func (o *outage) recovered(now time.Time) (down time.Duration, tries int, ok bool) {
	if o.fails == 0 {
		return 0, 0, false
	}
	down, tries = now.Sub(o.since), o.fails
	*o = outage{}
	return down, tries, true
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// rexEventLoop keeps one `rex events` stream open and restarts it with a
// backoff. After a restart it asks for a scan, because events were missed.
func (d *daemon) rexEventLoop(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		started := d.now()
		evs, errs := d.rx.Events(ctx)
		for evs != nil || errs != nil {
			select {
			case <-ctx.Done():
				return
			case event, ok := <-evs:
				if !ok {
					evs = nil
					continue
				}
				jobEvent := event
				d.regq.push(regJob{run: func(ctx context.Context) ([]registry.Change, error) {
					return d.reg.RexEvent(ctx, jobEvent)
				}})
			case err, ok := <-errs:
				if !ok {
					errs = nil
					continue
				}
				var pe *rex.ParseError
				var de *rex.DroppedError
				switch {
				case errors.As(err, &pe):
					d.log.Debug("rex events: unreadable line")
				case errors.As(err, &de):
					d.log.Warn("rex events: events dropped", "count", de.Count)
					d.requestScan()
				default:
					d.log.Warn("rex events stream ended", "err", err)
				}
			}
		}
		if ctx.Err() != nil {
			return
		}
		if d.now().Sub(started) > 30*time.Second {
			backoff = time.Second
		}
		if !sleepCtx(ctx, backoff) {
			return
		}
		if backoff < 10*time.Second {
			backoff *= 2
		}
		d.requestScan()
	}
}

// spoolLoop reads the hook spool folder: on file system events and every second.
func (d *daemon) spoolLoop(ctx context.Context) {
	dir := d.cfg.SpoolDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		d.log.Error("create spool folder", "err", err)
		return
	}
	wake := make(chan struct{}, 1)
	if w, err := fsnotify.NewWatcher(); err == nil {
		defer w.Close()
		if err := w.Add(dir); err == nil {
			d.spawn(func() {
				for {
					select {
					case <-ctx.Done():
						return
					case _, ok := <-w.Events:
						if !ok {
							return
						}
						select {
						case wake <- struct{}{}:
						default:
						}
					case _, ok := <-w.Errors:
						if !ok {
							return
						}
					}
				}
			})
		}
	}
	tk := time.NewTicker(d.timing.Spool)
	defer tk.Stop()
	for {
		d.processSpool(ctx, dir)
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
		case <-wake:
		}
	}
}

const (
	spoolMaxAge   = 24 * time.Hour
	spoolRetryFor = time.Minute
)

// processSpool applies the hook reports in the folder, oldest first, and
// deletes each file once it is applied. A report that cannot be applied yet
// (Rex is down) stays for a minute and is then dropped.
func (d *daemon) processSpool(ctx context.Context, dir string) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var names []string
	for _, e := range ents {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".json") || strings.HasPrefix(n, ".") {
			continue
		}
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if ctx.Err() != nil {
			return
		}
		path := filepath.Join(dir, n)
		fi, err := os.Stat(path)
		if err != nil {
			continue
		}
		age := time.Since(fi.ModTime())
		if age > spoolMaxAge {
			_ = os.Remove(path)
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		rep, err := registry.ParseSpool(data)
		if err != nil {
			d.log.Warn("spool file is not valid; deleting it", "file", n)
			_ = os.Remove(path)
			continue
		}
		done := make(chan error, 1)
		d.regq.push(regJob{run: func(ctx context.Context) ([]registry.Change, error) {
			return d.reg.Hook(ctx, rep)
		}, done: done})
		var herr error
		select {
		case herr = <-done:
		case <-ctx.Done():
			return
		}
		if herr != nil && age < spoolRetryFor {
			continue // try again on the next pass
		}
		_ = os.Remove(path)
	}
}
