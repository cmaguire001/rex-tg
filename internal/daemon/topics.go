package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"rex-tg/internal/format"
	"rex-tg/internal/registry"
	"rex-tg/internal/rex"
	"rex-tg/internal/sender"
	"rex-tg/internal/store"
	"rex-tg/internal/telegram"
	"rex-tg/internal/turn"
)

// topicLink is the link to a topic (Bot API 10.4).
func (d *daemon) topicLink(mtid int64) string {
	return fmt.Sprintf("https://t.me/%s/%d", d.botUser, mtid)
}

// convTitle returns the session's title; when the store has none it reads the
// transcript header.
func (d *daemon) convTitle(conv store.Conversation) string {
	if conv.Title != "" {
		return conv.Title
	}
	a, ok := d.adapters[conv.Runtime]
	if !ok {
		return ""
	}
	f, err := os.Open(conv.Transcript)
	if err != nil {
		return ""
	}
	defer f.Close()
	h, err := a.ReadHeader(f)
	if err != nil {
		return ""
	}
	return h.Title
}

func (d *daemon) tildePath(p string) string {
	if p == "" {
		return ""
	}
	if d.home != "" && (p == d.home || strings.HasPrefix(p, d.home+string(filepath.Separator))) {
		return "~" + strings.TrimPrefix(p, d.home)
	}
	return p
}

const topicClosePendingPrefix = "topic_close_pending:"

func topicClosePendingKey(threadID int64) string {
	return fmt.Sprintf("%s%d", topicClosePendingPrefix, threadID)
}

func (d *daemon) topicTerminating(threadID int64) bool {
	_, ok := d.terminatingTopics.Load(threadID)
	return ok
}

func (d *daemon) markTopicClosePending(threadID int64) {
	if err := d.st.Set(d.ctx, topicClosePendingKey(threadID), "1"); err != nil {
		d.log.Warn("save pending topic close", "thread", threadID, "err", err)
	}
}

func (d *daemon) clearTopicClosePending(threadID int64) {
	if err := d.st.Delete(d.ctx, topicClosePendingKey(threadID)); err != nil {
		d.log.Warn("clear pending topic close", "thread", threadID, "err", err)
	}
}

func topicCloseSettled(err error) bool {
	switch telegram.Classify(err) {
	case telegram.ClassNone, telegram.ClassThreadNotFound, telegram.ClassNotModified, telegram.ClassBadRequest:
		return true
	default:
		return false
	}
}

// threadOf returns the open topic whose current session is conv.
func (d *daemon) threadOf(conv int64) (store.Thread, bool) {
	th, ok, err := d.st.ThreadByConversation(d.ctx, conv)
	if err != nil || !ok || th.CurrentConversationID != conv || th.Status == store.ThreadClosed {
		return store.Thread{}, false
	}
	if d.topicTerminating(th.ID) {
		return store.Thread{}, false
	}
	return th, true
}

// onChanges applies the registry's changes (flow 1).
const processStartTimeResolution = time.Second // ps lstart reports process starts to whole seconds.

func routineBoardStatusChanges(chs []registry.Change) bool {
	if len(chs) == 0 {
		return false
	}
	for _, c := range chs {
		if c.Kind != registry.StateChanged || (c.State != "working" && c.State != "idle" && c.State != "done") {
			return false
		}
	}
	return true
}

func processStartedDuringRun(processStartedAt, daemonStartedAt time.Time) bool {
	return !processStartedAt.IsZero() && processStartedAt.After(daemonStartedAt.Add(-processStartTimeResolution))
}

func (d *daemon) onChanges(chs []registry.Change) {
	if len(chs) > 0 {
		if routineBoardStatusChanges(chs) {
			d.boardStatusDirty()
		} else {
			d.boardDirty() // a structural or important state change
		}
	}
	for _, c := range chs {
		d.logAgentTransition(c)
		switch c.Kind {
		case registry.SessionStopped:
			if c.Block != "" {
				d.newAgentBlocks.Delete(c.Block)
			}
			d.stopTailer(c.ConversationID, true)
		case registry.TakeOver, registry.Resume:
			if c.Block != "" {
				d.newAgentBlocks.Delete(c.Block)
			}
			if !d.topicTerminating(c.ThreadID) {
				d.attach(c)
			}
		case registry.TopicOffline:
			d.topicOffline(c)
		case registry.TopicLive:
			d.clearCompletedRecreateOnResume(c)
			if d.topicTerminating(c.ThreadID) {
				d.markTopicClosePending(c.ThreadID)
				if _, err := d.st.SetThreadStatusIf(d.ctx, c.ThreadID, store.ThreadLive, store.ThreadOffline); err != nil {
					d.log.Warn("keep terminating topic offline", "thread", c.ThreadID, "err", err)
				}
				continue
			}
			if th, err := d.st.Thread(d.ctx, c.ThreadID); err == nil && th.Status != store.ThreadClosed {
				n := d.nextN(fmt.Sprintf("livn:%d", th.ID))
				name := "The agent"
				if conv, err := d.st.Conversation(d.ctx, c.ConversationID); err == nil {
					name = string(conv.Runtime)
					d.rename(th.ID) // the 🔴 goes away
				}
				d.notice(th.ID, fmt.Sprintf("live:%d:%d", th.ID, n), "🟢 "+format.Escape(name)+" is running again.")
				d.dirty[th.ID] = true
			}
		case registry.StateChanged:
			d.onState(c)
		case registry.SessionStarted:
			_, managedNew := d.newAgentBlocks.LoadAndDelete(c.Block)
			_, linked := d.threadOf(c.ConversationID)
			// A new conversation discovered during this run opens automatically.
			// The process-start fence leaves already-running sessions manual after restart.
			if d.cfg.Agents.AutoOpenTopics && d.ownerChat != 0 && c.NewConversation && c.Start.FromStart &&
				processStartedDuringRun(c.ProcessStartedAt, d.startedAt) && !managedNew && !linked {
				d.openTopic(c.PaneID, 0, "new_session", func(string, bool) {})
			}
		case registry.PaneGone:
			if c.Block != "" {
				d.newAgentBlocks.Delete(c.Block)
			}
		case registry.ResumeBusy:
			if c.Block != "" {
				d.newAgentBlocks.Delete(c.Block)
			}
		}
	}
}

// attach makes a session the current one of a topic: divider, tailer, backfill.
func (d *daemon) attach(c registry.Change) {
	ctx := d.ctx
	th, err := d.st.Thread(ctx, c.ThreadID)
	if err != nil || th.Status == store.ThreadClosed {
		return
	}
	if d.topicTerminating(th.ID) {
		return
	}
	conv, err := d.st.Conversation(ctx, c.ConversationID)
	if err != nil {
		d.log.Warn("attach: conversation", "err", err)
		return
	}
	for cid, tl := range d.tailers {
		if tl.thread == th.ID && cid != conv.ID {
			d.stopTailer(cid, false)
		}
	}
	if c.Divider != "" {
		n := d.nextN(fmt.Sprintf("divn:%d:%d", th.ID, conv.ID))
		d.enqueue(store.OutboxItem{
			ThreadID: th.ID, Key: fmt.Sprintf("divider:%d:%d:%d", th.ID, conv.ID, n), Kind: "divider", Silent: true,
			Parts: []store.PartContent{{Content: "── " + format.Escape(c.Divider) + " ──", Format: store.FormatHTML}},
		})
	}
	if err := d.startTailer(conv, th.ID, c.Start); err != nil {
		d.log.Warn("start tailer", "thread", th.ID, "err", err)
	}
	d.tracker(th)
	d.dirty[th.ID] = true
	if c.Kind == registry.TakeOver {
		d.rename(th.ID)
	}
}

// desiredName is the topic name for a session (see topicName). It may read
// the transcript, so it runs in a worker.
func (d *daemon) desiredName(th store.Thread, conv store.Conversation) string {
	label := ""
	if p, ok, err := d.st.PaneByConversation(d.ctx, conv.ID); err == nil && ok {
		label = p.Label
	}
	return topicName(d.nameLabel(th, label), conv.Runtime, conv.CWD, d.convTitle(conv))
}

// Keys of a topic's tab names (kv): the label rex-tg gave the tab last, and
// a name that someone else gave it.
func tabSetKey(thread int64) string  { return fmt.Sprintf("tab_set:%d", thread) }
func tabUserKey(thread int64) string { return fmt.Sprintf("tab_user:%d", thread) }

// nameLabel is the name a topic and its tab are named after: a name that you
// (or an agent, with rex window rename) gave the tab, else the pane's label.
func (d *daemon) nameLabel(th store.Thread, paneLabel string) string {
	if u, ok, err := d.st.Get(d.ctx, tabUserKey(th.ID)); err == nil && ok && strings.TrimSpace(u) != "" {
		return u
	}
	return paneLabel
}

// evRename asks the core to rename a topic now (a name source changed).
type evRename struct{ thread int64 }

func (d *daemon) onRename(e evRename) {
	th, err := d.st.Thread(d.ctx, e.thread)
	if err != nil || th.Status == store.ThreadClosed {
		return
	}
	d.rename(th.ID)
}

// nameSyncInterval is how often topic names are compared with their pane and
// session names. A pane name or a session name can change at any time.
const nameSyncInterval = 30 * time.Second

// syncNames renames each topic whose pane name, session name, or state
// changed.
func (d *daemon) syncNames() {
	threads, err := d.st.Threads(d.ctx, store.ThreadLive, store.ThreadOffline)
	if err != nil {
		return
	}
	for _, th := range threads {
		if th.CurrentConversationID == 0 {
			continue
		}
		d.rename(th.ID)
	}
}

// nameSync has one worker per topic. Requests during an edit collapse
// into one fresh read, including a possible change of conversation.
type nameSync struct {
	running, dirty bool     // under topicLockMu
	retry          autoEdit // only the running worker accesses this
}

func (d *daemon) rename(id int64) {
	d.topicLockMu.Lock()
	if d.nameSyncs == nil {
		d.nameSyncs = make(map[int64]*nameSync)
	}
	s := d.nameSyncs[id]
	if s == nil {
		s = &nameSync{}
		d.nameSyncs[id] = s
	}
	if s.running {
		s.dirty = true
		d.topicLockMu.Unlock()
		return
	}
	s.running = true
	d.topicLockMu.Unlock()

	d.spawn(func() {
		for {
			d.syncTopicName(id, &s.retry)
			d.topicLockMu.Lock()
			if !s.dirty || d.ctx.Err() != nil {
				s.running = false
				if s.retry.key == "" || d.ctx.Err() != nil {
					delete(d.nameSyncs, id)
				}
				d.topicLockMu.Unlock()
				return
			}
			s.dirty = false
			d.topicLockMu.Unlock()
		}
	})
}

func (d *daemon) syncTopicName(id int64, retry *autoEdit) {
	unlock := d.lockTopic(id)
	defer unlock()
	th, err := d.st.Thread(d.ctx, id)
	if err != nil || th.Status == store.ThreadClosed || th.CurrentConversationID == 0 {
		*retry = autoEdit{}
		return
	}
	conv, err := d.st.Conversation(d.ctx, th.CurrentConversationID)
	if err != nil {
		return
	}
	var name string
	if th.Status == store.ThreadOffline {
		// The session left its pane, so the pane's name is not known any
		// more: keep the name and mark it.
		old := strings.TrimPrefix(th.Name, offlineMark)
		if t := tidyName(old, folderBase(conv.CWD)); t != "" {
			old = shortName(t, maxTopicName) // a name from before tidyName
		}
		name = statusName(th, old)
	} else {
		name = d.desiredName(th, conv)
	}
	if name == th.Name {
		d.syncTab(th, conv) // the tab may differ although the topic does not
		return
	}
	if !retry.ready(name, d.now()) {
		return
	}
	err = d.editTopicFor(th, name, "topic_name_sync", retry.key == name && retry.failures > 0)
	switch c := telegram.Classify(err); c {
	case telegram.ClassNone, telegram.ClassNotModified:
		*retry = autoEdit{}
		if err := d.st.SetThreadName(d.ctx, th.ID, name); err != nil {
			d.log.Warn("rename topic", "err", err)
		}
		// The evidence of a rename: Telegram sends the bot no notice of
		// its own renames in a private chat (seen live). "not_modified":
		// Telegram says the topic has the name already.
		d.log.Info("topic renamed", "thread", th.ID, "telegram", c.String())
		d.syncTab(th, conv)
	case telegram.ClassThreadNotFound:
		d.emit(evSender{sender.Event{Kind: sender.ThreadGone, ThreadID: th.ID}}) // the user deleted it
	default:
		retry.failed(name, err, d.now())
		if d.ctx.Err() == nil {
			d.log.Warn("editForumTopic", "result", c.String())
		}
	}
}

// tabSessionTTL is how long syncTab reuses the list of Rex sessions: one
// name check runs syncTab for every topic, and they need one list only.
const tabSessionTTL = 20 * time.Second

// tabSessionList returns the Rex sessions, at most tabSessionTTL old. The
// caller holds tabMu.
func (d *daemon) tabSessionList() ([]rex.Session, error) {
	if now := d.now(); d.tabSessions != nil && now.Sub(d.tabSessionsAt) < tabSessionTTL {
		return d.tabSessions, nil
	}
	ss, err := d.rx.Sessions(d.ctx)
	if err != nil {
		return nil, err
	}
	d.tabSessions, d.tabSessionsAt = ss, d.now()
	return ss, nil
}

// inOwnSession tells whether a Rex session is the one of /new
// (rex.new_session). The caller holds tabMu. A cached list that predates the
// session that /new just made is read again once.
func (d *daemon) inOwnSession(session string) (bool, error) {
	sessions, err := d.tabSessionList()
	if err != nil {
		return false, err
	}
	own, ok := d.ownSession(sessions)
	if !ok && d.now().Sub(d.tabSessionsAt) > time.Second {
		d.tabSessions = nil
		if sessions, err = d.tabSessionList(); err != nil {
			return false, err
		}
		own, ok = d.ownSession(sessions)
	}
	return ok && own.ID == session, nil
}

// syncTab gives the Rex tab of an agent the name that goes with its topic
// (worker): the topic's name, or the folder and agent form when the topic has
// only the folder fallback, with a 🔴 in front while the topic is offline. th
// is the stored state. Nothing happens when the tab already has the name, so
// the 30-second name check costs no rename. Only tabs of the session for /new
// (rex.new_session) are renamed: rex-tg made them, and the other tabs are
// the user's. A failure is only logged: the next name check tries again.
func (d *daemon) syncTab(th store.Thread, conv store.Conversation) {
	want := strings.TrimSpace(d.cfg.Rex.NewSession)
	if want == "" {
		return
	}
	p, ok, err := d.st.PaneByConversation(d.ctx, conv.ID)
	if err == nil && !ok && th.Status == store.ThreadOffline {
		// The agent left, but its pane is open and empty: that is its tab.
		// (A pane that another session took is not.)
		var panes []store.Pane
		if panes, err = d.st.Panes(d.ctx); err == nil {
			if i := slices.IndexFunc(panes, func(q store.Pane) bool { return q.ConversationID == 0 && q.LastConversationID == conv.ID }); i >= 0 {
				p, ok = panes[i], true
			}
		}
	}
	if err != nil || !ok || p.Session == "" || p.Block == "" || !p.GoneAt.IsZero() {
		return
	}
	d.tabMu.Lock() // two syncs must not pick the same unique name
	defer d.tabMu.Unlock()
	isOwn, err := d.inOwnSession(p.Session)
	if err != nil {
		d.log.Warn("rename tab: list sessions", "err", err)
		return
	}
	if !isOwn {
		return // a tab of the user's own sessions
	}
	blocks, err := d.rx.Blocks(d.ctx, p.Session)
	if err != nil {
		d.log.Warn("rename tab: list panes", "err", err)
		return
	}
	j := slices.IndexFunc(blocks, func(b rex.Block) bool { return b.ID == p.Block })
	if j < 0 || blocks[j].WindowID == "" {
		return
	}
	window := blocks[j].WindowID
	hasAgent := func(block string) bool {
		q, ok, err := d.st.PaneByBlock(d.ctx, p.Host, block)
		return err == nil && ok && q.ConversationID != 0
	}
	if tabOwner(blocks, window, p.Block, hasAgent) != p.Block {
		return // another agent in this tab names it
	}
	windows, err := d.rx.Windows(d.ctx, p.Session)
	if err != nil {
		d.log.Warn("rename tab: list tabs", "err", err)
		return
	}
	k := slices.IndexFunc(windows, func(w rex.Window) bool { return w.ID == window })
	if k < 0 {
		return
	}
	current := windows[k].Label
	set, hasSet, _ := d.st.Get(d.ctx, tabSetKey(th.ID))
	if hasSet && current != set && strings.TrimSpace(current) != "" && th.Status != store.ThreadOffline {
		// Someone else named the tab (you, or an agent with rex window
		// rename): the name stays, and the topic takes it. A " #2" goes only
		// when rex-tg had added it; one that was typed stays.
		name := strings.TrimPrefix(current, offlineMark)
		if sfx := tabSuffix.FindString(set); sfx != "" && strings.HasSuffix(name, sfx) {
			name = strings.TrimSuffix(name, sfx)
		}
		name = cleanLabel(name)
		if paneName(name) == "" { // "shell", "zsh": no name that anyone chose
			_ = d.st.Set(d.ctx, tabSetKey(th.ID), current)
			return
		}
		if name == tabLabel(conv.CWD, string(conv.Runtime)) {
			// Back to the "<folder> · <agent>" form: rex-tg names the tab
			// and the topic again.
			_ = d.st.Delete(d.ctx, tabUserKey(th.ID))
			_ = d.st.Set(d.ctx, tabSetKey(th.ID), current)
			d.log.Info("tab named back to its agent form; rex-tg names it again", "thread", th.ID)
			d.emit(evRename{thread: th.ID})
			return
		}
		if err := d.st.Set(d.ctx, tabUserKey(th.ID), name); err != nil {
			d.log.Warn("tab name: keep", "err", err)
			return
		}
		_ = d.st.Set(d.ctx, tabSetKey(th.ID), current)
		d.log.Info("tab renamed outside rex-tg; the topic follows it", "thread", th.ID)
		d.emit(evRename{thread: th.ID})
		return
	}
	var label string
	if th.Status == store.ThreadOffline {
		label = offlineTabName(current)
	} else {
		var others []string
		for _, w := range windows {
			if w.ID != window {
				others = append(others, w.Label)
			}
		}
		if u, ok, _ := d.st.Get(d.ctx, tabUserKey(th.ID)); ok && strings.TrimSpace(u) != "" {
			label = uniqueTabName(u, others) // the name someone gave it, as it was typed
		} else {
			label = uniqueTabName(tabName(p.Label, conv.Runtime, conv.CWD, d.convTitle(conv), current), others)
		}
	}
	if label == "" || label == current {
		if !hasSet || set != current {
			_ = d.st.Set(d.ctx, tabSetKey(th.ID), current) // what the tab is named now, as rex-tg wants
		}
		return
	}
	if d.ownerCheck(d.ctx) != nil {
		return // unpaired since the checks above: no rename dispatch
	}
	if err := d.rx.RenameWindow(d.ctx, p.Session, window, label); err != nil {
		d.log.Warn("rename tab", "window", window, "err", err)
		return
	}
	_ = d.st.Set(d.ctx, tabSetKey(th.ID), label)
}

// topicOffline records the end of an agent session, posts a final notice,
// then closes the Telegram topic while keeping its history.
func (d *daemon) topicOffline(c registry.Change) {
	th, _, current, err := d.st.CurrentTopicConversation(d.ctx, c.ThreadID, c.ConversationID)
	if err != nil || !current || th.Status != store.ThreadOffline {
		return // a delayed stop must not close a topic that has since resumed or changed owners
	}
	if d.preserveExpectedRecreateExit(c) {
		return
	}
	if _, loaded := d.terminatingTopics.LoadOrStore(th.ID, &topicTermination{}); loaded {
		return
	}
	d.markTopicClosePending(th.ID)
	conv, cerr := d.st.Conversation(d.ctx, c.ConversationID)
	name := "The agent"
	if cerr == nil {
		name = string(conv.Runtime)
	}
	n := d.nextN(fmt.Sprintf("offn:%d", th.ID))
	d.notice(th.ID, fmt.Sprintf("offline:%d:%d", th.ID, n), offlineText(name, c.Reason))
	if tr, ok := d.trackers[th.ID]; ok {
		d.perform(th, tr.State(turn.StateStopped, d.now()))
	}
	d.stopTailer(c.ConversationID, true)
	d.closeAlerts(th, store.AlertGone)
	d.dirty[th.ID] = true
	d.maybeCloseStoppedTopic(th.ID)
}

// closeRestoredOfflineTopics resumes persisted close attempts before the
// registry worker starts. The marker also covers a resume racing with close or
// a daemon stop before the core handles the registry event.
func (d *daemon) closeRestoredOfflineTopics() {
	threads, err := d.st.Threads(d.ctx, store.ThreadOffline)
	if err != nil {
		d.log.Warn("restore stopped topics", "err", err)
		return
	}
	targets := make(map[int64]store.Thread, len(threads))
	for _, th := range threads {
		targets[th.ID] = th
	}
	keys, err := d.st.KeysWithPrefix(d.ctx, topicClosePendingPrefix)
	if err != nil {
		d.log.Warn("list pending topic closes", "err", err)
	}
	for _, key := range keys {
		id, err := strconv.ParseInt(strings.TrimPrefix(key, topicClosePendingPrefix), 10, 64)
		if err != nil {
			d.log.Warn("invalid pending topic close key", "key", key, "err", err)
			continue
		}
		th, err := d.st.Thread(d.ctx, id)
		if err != nil {
			d.log.Warn("load pending topic close", "thread", id, "err", err)
			continue
		}
		targets[id] = th
	}
	for _, th := range targets {
		if d.ctx.Err() != nil {
			return
		}
		if d.preserveRestoredOfflineRecreateTopic(th) {
			continue
		}
		d.terminatingTopics.Store(th.ID, &topicTermination{})
		d.markTopicClosePending(th.ID)
		d.closeStoppedTopic(th)
	}
}

// maybeCloseStoppedTopic waits for the stopped turn and any in-flight paste to
// finish before closing Telegram. Their final progress and safety notices stay
// ahead of the close call.
func (d *daemon) maybeCloseStoppedTopic(threadID int64) {
	if !d.topicTerminating(threadID) || d.delivering[threadID] != nil {
		return
	}
	if tr := d.trackers[threadID]; tr != nil && tr.Snapshot().Phase == "ending" {
		return
	}
	th, err := d.st.Thread(d.ctx, threadID)
	if err != nil || th.Status == store.ThreadClosed {
		return
	}
	d.closeStoppedTopic(th)
}

// closeStoppedTopic closes Telegram only after higher-priority outbox messages
// (including the stop notice) have had a chance to send. The local thread is
// closed when the call finishes, even if Telegram's outcome is unknown.
func (d *daemon) closeStoppedTopic(th store.Thread) {
	v, ok := d.terminatingTopics.Load(th.ID)
	if !ok || !v.(*topicTermination).closeStarted.CompareAndSwap(false, true) {
		return
	}
	d.spawn(func() {
		err := d.closeTopicInTelegram(th)
		settled := topicCloseSettled(err)
		if !settled && d.ctx.Err() == nil {
			d.log.Warn("close stopped topic; retrying on next start", "thread", th.ID, "err", err)
		} else if err != nil && telegram.Classify(err) == telegram.ClassBadRequest && d.ctx.Err() == nil {
			d.log.Warn("Telegram rejected topic close; will not retry", "thread", th.ID, "err", err)
		}
		d.emit(evTopicClosed{threadID: th.ID, closeSettled: settled})
	})
}

func (d *daemon) closeTopicInTelegram(th store.Thread) error {
	return d.snd.Call(sender.PriorityEdit, func(ctx context.Context, tg *telegram.Client) error {
		return tg.CloseForumTopic(ctx, th.ChatID, th.MessageThreadID)
	})
}

// finishStoppedTopic detaches the ended session after Telegram's close
// attempt. A retryable failure stays marked so the next start can retry it.
func (d *daemon) finishStoppedTopic(threadID int64, closeSettled bool) {
	d.closeThread(threadID)
	if closeSettled {
		if th, err := d.st.Thread(d.ctx, threadID); err == nil && th.Status == store.ThreadClosed {
			d.clearTopicClosePending(threadID)
		}
	}
}

// offlineText is the notice for a stopped agent.
func offlineText(name, reason string) string {
	why := ""
	switch reason {
	case registry.ReasonPaneClosed:
		why = ": its Rex pane was closed"
	case registry.ReasonAgentExited:
		why = ": it exited, and the pane is still open"
	case registry.ReasonReplaced:
		why = ": another session took its pane"
	}
	return "🔴 " + format.Escape(name) + " stopped" + why + ".\nThis topic is no longer linked to the agent; its history stays here. If you resume the session, use /agents to open it in a new topic."
}

// statusName is the topic name to show for a thread: a 🔴 in front while
// its agent is stopped.
func statusName(th store.Thread, name string) string {
	if th.Status == store.ThreadOffline {
		return offlineMark + name
	}
	return name
}

// offlineMark leads the name of a topic whose agent stopped.
const offlineMark = "🔴 "

// onState feeds a pane state to the topic's turn tracker and opens or closes
// alerts (flow 1).
func (d *daemon) onState(c registry.Change) {
	th, ok := d.threadOf(c.ConversationID)
	if !ok {
		return
	}
	now := d.now()
	tr := d.tracker(th)
	d.perform(th, tr.State(turn.State(c.State), now))
	d.saveSnapshot(th.ID, tr)
	d.dirty[th.ID] = true
	delete(d.nextPrep, th.ID)

	if c.State == "blocked" {
		d.noteBlocked(c.ConversationID, now)
	} else {
		d.forgetBlocked(c.ConversationID)
	}
	if c.State == "blocked" && (c.StateKind == store.AlertPermission || c.StateKind == store.AlertQuestion || c.StateKind == "") {
		// An untyped blocked state is safe to expose only if alertContent can
		// recognize the screen as a question or explicit Yes/No confirmation.
		d.openAlert(th, c.StateKind)
		return
	}
	if c.State != "blocked" {
		d.promptEnded(th)
	}
}

// openTopic creates the Telegram topic for the session in a pane (flow 6).
// The `o:<pane id>` button calls it, and /new once its agent is ready.
// replyThread is the topic where the request came from (0 outside topics);
// the link to the new topic is posted there. answer reports the outcome of a
// button press: alert is set for a failure, which shows as a dialog.
func (d *daemon) openTopic(paneID, replyThread int64, source string, answer func(text string, alert bool)) {
	d.log.Info("topic open requested", "source", source)
	if d.opening[paneID] {
		d.log.Info("topic open already pending", "source", source)
		answer("Opening…", false)
		return
	}
	d.opening[paneID] = true
	chat := d.ownerChat
	d.spawn(func() {
		defer d.emit(evOpenDone{paneID})
		ctx := d.ctx
		views, err := d.reg.Agents(ctx)
		if err != nil {
			d.log.Warn("topic open failed", "source", source, "reason", "registry_error")
			answer("Something went wrong. Try /agents again.", true)
			return
		}
		var v *registry.AgentView
		for i := range views {
			if views[i].Pane.ID == paneID {
				v = &views[i]
			}
		}
		switch {
		case v == nil:
			d.log.Info("topic open deferred", "source", source, "reason", "pane_not_found")
			answer("That pane is gone. Use /agents again.", true)
			return
		case v.Thread != nil && d.topicTerminating(v.Thread.ID):
			d.log.Info("topic open deferred", "source", source, "reason", "topic_closing")
			answer("That topic is closing. Open the agent again from /agents in a moment.", true)
			return
		case v.Conversation == nil:
			d.log.Info("topic open deferred", "source", source, "reason", "waiting_for_session")
			answer("Waiting for the session file… It resolves at the agent's next prompt or turn end.", true)
			return
		}
		conv := *v.Conversation
		lockID := conv.ThreadID
		if v.Thread != nil && v.Thread.Status != store.ThreadClosed {
			lockID = v.Thread.ID
		}
		unlock := d.lockTopic(lockID)
		defer unlock()
		if lockID > 0 {
			deleted, err := d.topicDeletionConfirmed(lockID)
			if err != nil || deleted {
				answer("That topic was deleted. rex-tg will not make a replacement for this pane.", true)
				return
			}
		}
		title := d.convTitle(conv)
		name := topicName(v.Pane.Label, conv.Runtime, conv.CWD, title)
		var gone int64 // an ambiguous topic error: replace it only after validation
		var binding topicBinding
		if v.Thread != nil && v.Thread.Status != store.ThreadClosed {
			th := *v.Thread
			var ok bool
			binding, ok = d.topicBinding(th.ID, conv.ID)
			if !ok {
				answer("That topic's agent changed. Refresh /agents and try again.", true)
				return
			}
			switch d.checkTopicFor(th, "topic_open_existing_check") {
			case topicCheckPresent:
				if name != th.Name {
					d.rename(th.ID)
				}
				answer("", false)
				d.say(chat, replyThread, "↗ "+format.Escape(noAutoLink(name)), linkMarkup("Open topic", d.topicLink(th.MessageThreadID)))
				return
			case topicCheckDeleted:
				if d.detachDeletedTopic(binding) {
					answer("That Telegram topic was deleted. rex-tg will not make a replacement.", true)
				} else {
					answer("That Telegram topic was deleted. No replacement was made because its local link could not be safely detached.", true)
				}
				return
			case topicCheckThreadGone:
				gone = th.ID
			default:
				answer("", false)
				d.say(chat, replyThread, "↗ "+format.Escape(noAutoLink(name)), linkMarkup("Open topic", d.topicLink(th.MessageThreadID)))
				return
			}
		}
		if gone != 0 && !d.topicBindingCurrent(binding) {
			answer("That topic's agent changed. Refresh /agents and try again.", true)
			return
		}
		var ft telegram.ForumTopic
		attempt := 0
		err = d.snd.Call(sender.PriorityAlert, func(ctx context.Context, tg *telegram.Client) error {
			if err := d.ownerCheck(ctx); err != nil {
				return err
			}
			attempt++
			started := time.Now()
			t, err := tg.CreateForumTopic(ctx, chat, name)
			ft = t
			d.logTelegramOperation("topic_create", "createForumTopic", attempt, started, err,
				"source", source, "runtime", string(conv.Runtime), "block", v.Pane.Block)
			return err
		})
		if err != nil {
			d.log.Warn("topic open failed", "source", source, "runtime", string(conv.Runtime), "result", telegram.Classify(err).String())
			switch telegram.Classify(err) {
			case telegram.ClassUnknownOutcome:
				// The topic may exist anyway. By now the button press may be
				// too old to answer, so the note goes into the chat.
				answer("", false)
				d.say(chat, replyThread, "⚠️ Telegram did not answer in time. If no new topic appeared, open the agent again from /agents.", nil)
			case telegram.ClassNotSent:
				answer("", false)
				d.say(chat, replyThread, "⚠️ Could not reach Telegram. Open the agent again from /agents when the connection is back.", nil)
			default:
				answer("Could not create the topic. Is Threaded Mode on for the bot?", true)
			}
			return
		}
		if gone != 0 {
			// Close the old link before the new one claims this conversation.
			done := make(chan struct{})
			d.emit(evCloseTopicLink{threadID: gone, convID: conv.ID, done: done})
			select {
			case <-done:
			case <-ctx.Done():
				return
			}
		}
		ready := make(chan bool, 1)
		d.emit(evTopicCreated{chatID: chat, threadID: ft.MessageThreadID, name: name, convID: conv.ID, title: title, ready: ready})
		select {
		case initialized := <-ready:
			if !initialized {
				d.log.Warn("topic open failed", "source", source, "runtime", string(conv.Runtime), "reason", "topic_setup_failed")
				answer("Could not finish setting up the topic. Use /agents to open it.", true)
				return
			}
		case <-ctx.Done():
			return
		}
		d.log.Info("topic linked", "source", source, "runtime", string(conv.Runtime))
		answer("Topic created", false)
		d.say(chat, replyThread, "🔗 Opened "+format.Escape(noAutoLink(name)), linkMarkup("Open topic", d.topicLink(ft.MessageThreadID)))
	})
}

type topicCheck int

const (
	topicCheckUnknown topicCheck = iota
	topicCheckPresent
	topicCheckThreadGone
	topicCheckDeleted
)

// checkTopic verifies one stored topic with a non-message edit using its exact
// saved name and IDs. The shared thread-not-found class is not deletion proof.
func (d *daemon) checkTopic(th store.Thread) topicCheck {
	return d.checkTopicFor(th, "topic_presence_check")
}

func (d *daemon) checkTopicFor(th store.Thread, operation string) topicCheck {
	if th.ID <= 0 || th.ChatID == 0 || th.MessageThreadID <= 0 || th.Name == "" {
		return topicCheckUnknown
	}
	err := d.editTopicFor(th, th.Name, operation, false)
	if verifiedTopicDeletionResponse(err) {
		return topicCheckDeleted
	}
	switch telegram.Classify(err) {
	case telegram.ClassNone, telegram.ClassNotModified:
		return topicCheckPresent
	case telegram.ClassThreadNotFound:
		return topicCheckThreadGone
	default:
		if err != nil && d.ctx.Err() == nil {
			d.log.Warn("check topic", "operation", operation, "thread", th.ID, "result", telegram.Classify(err).String())
		}
		return topicCheckUnknown
	}
}

type topicBinding struct {
	thread  store.Thread
	conv    store.Conversation
	pane    store.Pane
	hasPane bool
}

func (d *daemon) lockTopic(threadID int64) func() {
	if threadID <= 0 {
		return func() {}
	}
	d.topicLockMu.Lock()
	if d.topicLocks == nil {
		d.topicLocks = make(map[int64]*sync.Mutex)
	}
	lock := d.topicLocks[threadID]
	if lock == nil {
		lock = &sync.Mutex{}
		d.topicLocks[threadID] = lock
	}
	d.topicLockMu.Unlock()
	lock.Lock()
	return lock.Unlock
}

func (d *daemon) topicBinding(threadID, convID int64) (topicBinding, bool) {
	th, conv, ok, err := d.st.CurrentTopicConversation(d.ctx, threadID, convID)
	if err != nil || !ok || conv.ThreadID != threadID {
		return topicBinding{}, false
	}
	b := topicBinding{thread: th, conv: conv}
	pane, found, err := d.st.PaneByConversation(d.ctx, convID)
	if err != nil {
		return topicBinding{}, false
	}
	if found {
		b.pane, b.hasPane = pane, true
	}
	return b, true
}

func (d *daemon) topicConversationCurrent(b topicBinding) bool {
	th, conv, ok, err := d.st.CurrentTopicConversation(d.ctx, b.thread.ID, b.conv.ID)
	return err == nil && ok && th.ChatID == b.thread.ChatID && th.MessageThreadID == b.thread.MessageThreadID &&
		conv.ThreadID == b.conv.ThreadID && conv.NativeID == b.conv.NativeID && conv.Runtime == b.conv.Runtime &&
		conv.Transcript == b.conv.Transcript
}

func (d *daemon) topicBindingCurrent(b topicBinding) bool {
	if !d.topicConversationCurrent(b) {
		return false
	}
	if !b.hasPane {
		return true
	}
	p, found, err := d.st.PaneByConversation(d.ctx, b.conv.ID)
	return err == nil && found && p.ID == b.pane.ID && p.Host == b.pane.Host && p.Session == b.pane.Session &&
		p.Block == b.pane.Block && p.ConversationID == b.pane.ConversationID && p.PID == b.pane.PID &&
		p.ProcessName == b.pane.ProcessName && p.GoneAt.IsZero()
}

func topicDeletionKey(threadID int64) string {
	return fmt.Sprintf("verified_topic_deletion:%d", threadID)
}

const topicDeletionMarker = "confirmed; pane preserved because Rex block close lacks an atomic pane-occupant guard"

func (d *daemon) topicDeletionConfirmed(threadID int64) (bool, error) {
	if threadID <= 0 {
		return false, nil
	}
	_, ok, err := d.st.Get(d.ctx, topicDeletionKey(threadID))
	return ok, err
}

func verifiedTopicDeletionResponse(err error) bool {
	var api *telegram.APIError
	if !errors.As(err, &api) || api.Method != "editForumTopic" || api.Code != 400 {
		return false
	}
	description := strings.ToLower(strings.TrimSpace(api.Description))
	description = strings.TrimSpace(strings.TrimPrefix(description, "bad request:"))
	return description == "topic_deleted" || description == "message thread not found"
}

// detachDeletedTopic records Telegram's confirmed deletion and detaches only
// the still-current local link. Rex block close has no atomic occupant guard,
// so the linked pane is deliberately left open.
func (d *daemon) detachDeletedTopic(b topicBinding) bool {
	if !d.topicConversationCurrent(b) {
		return false
	}
	key := topicDeletionKey(b.thread.ID)
	_, recorded, err := d.st.Get(d.ctx, key)
	if err != nil {
		d.log.Warn("record deleted topic", "thread", b.thread.ID, "err", err)
		return false
	}
	if !recorded {
		if err := d.st.Set(d.ctx, key, topicDeletionMarker); err != nil {
			d.log.Warn("record deleted topic", "thread", b.thread.ID, "err", err)
			return false
		}
		d.log.Warn("compatibility blocker: Rex block close has no atomic pane-occupant guard; preserving pane for deleted Telegram topic", "thread", b.thread.ID)
	}
	if !d.topicConversationCurrent(b) {
		return false
	}
	d.emit(evCloseTopicLink{threadID: b.thread.ID, convID: b.conv.ID})
	return true
}

func (d *daemon) resolveThreadGone(threadID int64) {
	unlock := d.lockTopic(threadID)
	defer unlock()
	th, err := d.st.Thread(d.ctx, threadID)
	if err != nil || th.Status == store.ThreadClosed {
		return
	}
	binding, ok := d.topicBinding(threadID, th.CurrentConversationID)
	if !ok {
		return
	}
	switch d.checkTopicFor(binding.thread, "topic_send_failure") {
	case topicCheckDeleted:
		d.detachDeletedTopic(binding)
	case topicCheckThreadGone:
		d.emit(evCloseTopicLink{threadID: threadID, convID: binding.conv.ID})
	}
}

// linkMarkup formats an inline link to a Telegram topic.
func linkMarkup(label, url string) *telegram.InlineKeyboardMarkup {
	return &telegram.InlineKeyboardMarkup{InlineKeyboard: [][]telegram.InlineKeyboardButton{{{Text: "↗ " + label, URL: url}}}}
}

// closeForumTopic closes a Telegram topic that could not be linked or initialized.
func (d *daemon) closeForumTopic(chatID, threadID int64) {
	d.spawn(func() {
		if err := d.snd.Call(sender.PriorityEdit, func(ctx context.Context, tg *telegram.Client) error {
			return tg.CloseForumTopic(ctx, chatID, threadID)
		}); err != nil && d.ctx.Err() == nil {
			d.log.Warn("close unfinished topic", "thread", threadID, "err", err)
		}
	})
}

// onTopicCreated links the new topic and posts the intro card and backfill.
// It acknowledges setup only after the intro is durably in the outbox, so the
// sender cannot publish the source-chat link before the topic is initialized.
func (d *daemon) onTopicCreated(e evTopicCreated) {
	ready := false
	if e.ready != nil {
		defer func() { e.ready <- ready }()
	}
	ctx := d.ctx
	conv, err := d.st.Conversation(ctx, e.convID)
	if err != nil {
		d.log.Warn("link topic: conversation", "err", err)
		d.closeForumTopic(e.chatID, e.threadID)
		return
	}
	th, err := d.st.LinkTopic(ctx, e.chatID, e.threadID, conv.ID, e.name, d.now())
	if err != nil {
		d.log.Warn("link topic", "err", err)
		d.closeForumTopic(e.chatID, e.threadID)
		return
	}
	// A new topic starts in the configured display mode.
	if m := d.cfg.Display.Mode; m != "" && m != th.Mode {
		if err := d.st.SetThreadSettings(ctx, th.ID, m, th.Verbose, th.Reasoning, th.Muted); err != nil {
			d.log.Warn("apply display mode", "thread", th.ID, "err", err)
		} else {
			th.Mode = m
		}
	}
	if !d.enqueue(store.OutboxItem{
		ThreadID: th.ID, Key: fmt.Sprintf("intro:%d", th.ID), Kind: "notice", Silent: true,
		Parts: []store.PartContent{{Content: d.introCard(th, conv, e.title), Format: store.FormatHTML}},
	}) {
		// A linked topic without an intro could receive transcript output before
		// the user can open it. Close it and let /agents create a fresh one.
		d.closeThread(th.ID)
		d.closeForumTopic(e.chatID, e.threadID)
		return
	}
	ready = true
	d.tracker(th)
	d.dirty[th.ID] = true
	if err := d.startTailer(conv, th.ID, registry.TailStart{AtEnd: true, Backfill: true}); err != nil {
		d.log.Warn("start tailer", "thread", th.ID, "err", err)
	}
	d.rename(th.ID) // the tab takes the topic's name
}

// introCard is the first message of a topic (design section 8.7).
func (d *daemon) introCard(th store.Thread, conv store.Conversation, title string) string {
	if title == "" {
		title = conv.NativeID
	}
	pane := ""
	paneID := int64(0)
	if p, ok, err := d.st.PaneByConversation(d.ctx, conv.ID); err == nil && ok {
		pane = paneName(p.Label)
		if pane == "" {
			pane = p.Block
		}
		paneID = p.ID
	}
	var b strings.Builder
	fmt.Fprintf(&b, "🔗 <b>Linked:</b> %s", agentHTML(conv.Runtime, conv.CWD))
	fmt.Fprintf(&b, "\nSession: %s", format.Escape(noAutoLink(format.Truncate(format.Redact(title), 100))))
	if pane != "" {
		fmt.Fprintf(&b, "\nRex: %s · pane #%d", format.Escape(noAutoLink(pane)), paneID)
	}
	if conv.CWD != "" {
		fmt.Fprintf(&b, "\nFolder: <code>%s</code>", format.Escape(d.tildePath(conv.CWD)))
	}
	input := "waits until idle"
	if d.cfg.InputSettings.WhileBusy == "steer" {
		input = "joins the running turn"
	}
	fmt.Fprintf(&b, "\nMode: %s · Input: %s", format.Escape(th.Mode), input)
	b.WriteString("\nWrite here to type into the pane. /help lists the commands.")
	return b.String()
}
