package daemon

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"rex-tg/internal/format"
	"rex-tg/internal/inbound"
	"rex-tg/internal/sender"
	"rex-tg/internal/store"
	"rex-tg/internal/telegram"
)

const (
	textOnly      = "Only text is supported for now."
	notLinkedText = "This topic is not linked to an agent. Use /attach to connect one here, or /agents to open a new topic."
)

// onUpdates stores and routes a batch of updates (flow 3). The poll offset
// moves only after this returns, so a stored update is never lost.
func (d *daemon) onUpdates(e evUpdates) {
	next := int64(0)
	for _, u := range e.ups {
		d.storeErr = nil
		d.onUpdate(u)
		if d.storeErr != nil {
			// Not stored: leave the offset at this update so Telegram sends it again.
			d.log.Error("update not stored; it will be fetched again", "update", u.UpdateID, "err", d.storeErr)
			d.storeErr = nil
			break
		}
		if u.UpdateID >= next {
			next = u.UpdateID + 1
		}
	}
	if next > 0 {
		d.kvSetInt("tg_offset", next)
	}
	*e.next = next
	close(e.done)
}

func (d *daemon) onUpdate(u telegram.Update) {
	switch {
	case u.CallbackQuery != nil:
		d.onCallback(u)
	case u.EditedMessage != nil:
		d.onEdited(u)
	case u.Message != nil:
		d.onMessage(u)
	}
}

// fromOwner is the sender check (design section 9.5, check 1).
func (d *daemon) fromOwner(from *telegram.User, chatID int64) bool {
	// The store is re-read, not only the in-memory owner: a command
	// arriving after the unpair transaction commits, while this daemon
	// still holds the old owner, is not from the owner any more.
	return d.ownerUser != 0 && from != nil && from.ID == d.ownerUser && chatID == d.ownerChat &&
		d.ownerCheck(d.ctx) == nil
}

// record stores an update before it is handled. inserted is false when the
// update was stored before (a repeat after a restart); err is a store error.
func (d *daemon) record(u telegram.Update, m *telegram.Message, kind, body string, threadID int64, state string) (inserted bool, err error) {
	in := store.Inbound{
		UpdateID: u.UpdateID, ChatID: m.Chat.ID, MessageThreadID: m.MessageThreadID, TGMessageID: m.MessageID,
		FromID: m.From.ID, Kind: kind, Body: body, ThreadID: threadID, State: state, CreatedAt: d.now(),
	}
	if kind == "text" {
		in.BodyHash = inbound.Hash(body)
	}
	// Queued text is conditional on the sender still being the paired
	// owner in the store, for the same reason as queueText: this
	// daemon can record an old owner's update after unpair, before
	// the restart. Done-state records are dedupe history and always
	// store.
	var ok bool
	if state == store.InboundQueued {
		ok, err = d.st.InsertInboundIf(d.ctx, in,
			"owner_user_id", strconv.FormatInt(m.From.ID, 10),
			"owner_chat_id", strconv.FormatInt(m.Chat.ID, 10),
			ownerEpochKV, strconv.FormatInt(d.ownerEpoch.Load(), 10))
	} else {
		ok, err = d.st.InsertInbound(d.ctx, in)
	}
	if err != nil {
		return false, fmt.Errorf("store update %d: %w", u.UpdateID, err)
	}
	return ok, nil
}

// recorded is record for handlers: a store error is kept in d.storeErr for
// onUpdates, and counts as "do not handle".
func (d *daemon) recorded(u telegram.Update, m *telegram.Message, kind, body string, threadID int64, state string) bool {
	ok, err := d.record(u, m, kind, body, threadID, state)
	if err != nil {
		d.storeErr = err
		return false
	}
	return ok
}

func (d *daemon) onMessage(u telegram.Update) {
	m := u.Message
	if m.From == nil {
		return
	}
	if d.ownerUser == 0 {
		d.tryPair(m)
		return
	}
	if !d.fromOwner(m.From, m.Chat.ID) {
		if m.From.IsBot && m.Chat.ID == d.ownerChat {
			// In the private chat, the only bot is this one: Telegram sends the
			// bot's own "topic created" notice as an update (seen live).
			d.log.Debug("own service message", "update", u.UpdateID)
			return
		}
		d.log.Info("update dropped: not the owner", "update", u.UpdateID, "from", m.From.ID)
		return
	}
	if m.WebAppData != nil {
		d.webAppData(u, m) // data from a Mini App; never typed into a pane
		return
	}
	if m.IsTopicMessage && m.MessageThreadID != 0 {
		d.topicMessage(u, m)
		return
	}
	d.mainMessage(u, m)
}

func (d *daemon) mainMessage(u telegram.Update, m *telegram.Message) {
	if m.Text == "" {
		if d.recorded(u, m, "other", "", 0, store.InboundDone) {
			d.say(m.Chat.ID, 0, textOnly, nil)
		}
		return
	}
	if d.newFolderText(u, m, false) {
		return
	}
	r := inbound.RouteText(m.Text, false, d.botUser)
	if r.Kind != inbound.RouteCommand {
		return
	}
	if isBookmarkSaveCommand(r.Command) {
		d.bookmarkMessage(u, m, 0)
		return
	}
	if !d.recorded(u, m, "command", m.Text, 0, store.InboundDone) {
		return
	}
	d.mainCommand(r, m.Chat.ID, 0, false)
}

func (d *daemon) topicMessage(u telegram.Update, m *telegram.Message) {
	th, ok, err := d.st.ThreadByTopic(d.ctx, m.Chat.ID, m.MessageThreadID)
	if err != nil || !ok || th.Status == store.ThreadClosed {
		// With Threaded Mode, a private chat has no main chat: Telegram puts
		// every message in a topic and creates one for a new conversation.
		// A topic that is not linked to an agent therefore works as the
		// main chat, and the answer stays in that topic.
		if m.Text != "" {
			if d.newFolderText(u, m, false) {
				return
			}
			if r := inbound.RouteText(m.Text, false, d.botUser); r.Kind == inbound.RouteCommand {
				if isBookmarkSaveCommand(r.Command) {
					d.bookmarkMessage(u, m, 0)
				} else if d.recorded(u, m, "command", m.Text, 0, store.InboundDone) {
					d.mainCommand(r, m.Chat.ID, m.MessageThreadID, false)
				}
				return
			}
		}
		if d.recorded(u, m, "other", "", 0, store.InboundDone) {
			d.say(m.Chat.ID, m.MessageThreadID, notLinkedText, nil)
		}
		return
	}
	d.lastThread = th.ID
	if m.Text == "" {
		d.media(u, m, th)
		return
	}
	if d.newFolderText(u, m, true) {
		return
	}
	if d.alertNote(u, m, th) {
		return
	}
	r := inbound.RouteText(m.Text, true, d.botUser)
	switch r.Kind {
	case inbound.RouteCommand:
		if isBookmarkSaveCommand(r.Command) {
			d.bookmarkMessage(u, m, th.ID)
		} else if d.recorded(u, m, "command", m.Text, th.ID, store.InboundDone) {
			d.topicCommand(u, m, th, r)
		}
	case inbound.RouteAgentText:
		// The row holds the text with its quote, as typed when it goes
		// alone; the joiner puts the quotes of joined parts after them all.
		quoted := agentQuote(r.Text, d.replyQuote(m, th))
		if !d.recorded(u, m, "text", inbound.WithReply(r.Text, quoted), th.ID, store.InboundQueued) {
			return
		}
		d.joining[u.UpdateID] = m.MessageID
		d.joiner.AddReply(th.ID, u.UpdateID, r.Text, quoted, d.now())
		d.dirty[th.ID] = true
	}
}

func (d *daemon) onEdited(u telegram.Update) {
	m := u.EditedMessage
	if m.From == nil || !d.fromOwner(m.From, m.Chat.ID) {
		return
	}
	if !d.recorded(u, m, "other", "", 0, store.InboundDone) {
		return
	}
	thread := int64(0)
	if m.IsTopicMessage {
		thread = m.MessageThreadID
	}
	d.say(m.Chat.ID, thread, "Edits are not sent to the agent.", nil)
}

// onCallback handles a button press. Every press is answered.
func (d *daemon) onCallback(u telegram.Update) {
	cb := u.CallbackQuery
	if cb.Message == nil || !d.fromOwner(&cb.From, cb.Message.Chat.ID) {
		d.answerCallback(cb.ID, "", false)
		return
	}
	parts := strings.Split(cb.Data, ":")
	if len(parts) >= 2 && parts[0] == bookmarkCallback {
		if id, err := strconv.ParseInt(parts[1], 10, 64); err == nil && id > 0 {
			switch {
			case len(parts) == 2:
				d.bookmarkButton(u, cb, id)
				return
			case len(parts) == 3 && parts[2] == bookmarkConfirmAction:
				d.bookmarkRemoveConfirm(u, cb, id)
				return
			}
		}
	}
	ok, err := d.st.InsertInbound(d.ctx, store.Inbound{
		UpdateID: u.UpdateID, ChatID: cb.Message.Chat.ID, MessageThreadID: cb.Message.MessageThreadID,
		TGMessageID: cb.Message.MessageID, FromID: cb.From.ID, Kind: "callback", Body: cb.Data,
		State: store.InboundDone, CreatedAt: d.now(),
	})
	if err != nil {
		d.storeErr = fmt.Errorf("store callback %d: %w", u.UpdateID, err)
		d.answerCallback(cb.ID, "", false)
		return
	}
	if !ok {
		return // answered before the restart
	}
	arg := func(i int) (int64, bool) {
		if i >= len(parts) {
			return 0, false
		}
		n, err := strconv.ParseInt(parts[i], 10, 64)
		return n, err == nil
	}
	switch parts[0] {
	case voiceSetupCallback:
		if len(parts) == 2 {
			d.voiceSetupButton(cb, parts[1])
			return
		}
	case quickReplyData:
		d.quickReplyButton(u.UpdateID, cb, parts)
		return
	case fileRetryCallback:
		if len(parts) == 2 {
			if id, ok := arg(1); ok && id > 0 {
				d.retryFileButton(u.UpdateID, cb, id)
				return
			}
		}
	case "ap":
		if offset, ok := arg(1); ok && offset >= 0 && offset <= 1_000_000 && cb.Message.MessageThreadID != 0 {
			d.answerCallback(cb.ID, "Refreshing agents…", false)
			d.attachCommandPage(cb.Message.Chat.ID, cb.Message.MessageThreadID, int(offset))
			return
		}
	case "at":
		if len(parts) == 2 {
			if id, ok := arg(1); ok && id > 0 {
				d.answerCallback(cb.ID, "This attach list is outdated. Run /attach again.", true)
				return
			}
		}
		if id, ok := arg(1); ok && id > 0 && len(parts) == 3 {
			if conv, valid := arg(2); valid && conv > 0 {
				d.attachAgentButton(u.UpdateID, cb, id, conv)
				return
			}
		}
	case "pk":
		if len(parts) == 5 && validPeekMode(parts[1]) {
			pane, paneOK := arg(2)
			conv, convOK := arg(3)
			thread, threadOK := arg(4)
			if paneOK && convOK && threadOK && pane > 0 && conv > 0 && thread >= 0 &&
				((thread == 0 && parts[1] == "attach") || (thread >= 0 && parts[1] == "agents")) {
				d.agentPeekButton(cb, parts[1], pane, conv, thread, false)
				return
			}
		}
	case "pr":
		if len(parts) == 5 && validPeekMode(parts[1]) {
			pane, paneOK := arg(2)
			conv, convOK := arg(3)
			thread, threadOK := arg(4)
			if paneOK && convOK && threadOK && pane >= 0 && conv > 0 && thread >= 0 &&
				((thread == 0 && pane > 0) || (thread > 0 && pane >= 0)) {
				d.agentPeekButton(cb, parts[1], pane, conv, thread, true)
				return
			}
		}
	case "pa":
		if len(parts) == 3 {
			pane, paneOK := arg(1)
			conv, convOK := arg(2)
			if paneOK && convOK && pane > 0 && conv > 0 {
				d.attachAgentButton(u.UpdateID, cb, pane, conv)
				return
			}
		}
	case "pc":
		if len(parts) == 1 {
			d.closeAgentPeek(cb)
			return
		}
	case "o":
		if id, ok := arg(1); ok {
			var replyThread int64 // answer where the button was pressed
			if cb.Message != nil {
				replyThread = cb.Message.MessageThreadID
			}
			d.openTopic(id, replyThread, "agents_button", func(text string, alert bool) { d.answerCallback(cb.ID, text, alert) })
			return
		}
	case "s":
		if id, ok := arg(1); ok && len(parts) <= 3 {
			limit := int64(0) // legacy buttons had no advertised count
			if len(parts) == 3 {
				n, valid := arg(2)
				if !valid || n <= 0 {
					break
				}
				limit = n
			}
			d.sendNowButton(cb, id, limit)
			return
		}
	case "c":
		if id, ok := arg(1); ok {
			d.cancelButton(cb, id)
			return
		}
	case "a":
		id, ok1 := arg(1)
		idx, ok2 := arg(2)
		if ok1 && ok2 {
			d.spawn(func() {
				d.answerAlert(id, int(idx), cb.Message.MessageID, func(text string, isErr bool) { d.answerCallback(cb.ID, text, isErr) })
			})
			return
		}
	case "ag":
		chat, msg := cb.Message.Chat.ID, cb.Message.MessageID
		d.answerCallback(cb.ID, "", false)
		mac := d.macThreads()
		d.spawn(func() { d.refreshAgents(chat, msg, mac) })
		return
	case "rs":
		if id, ok := arg(1); ok {
			d.resendButton(u.UpdateID, cb, id)
			return
		}
	case "nw":
		d.newButton(cb, parts[1:])
		return
	case macAnswerData:
		d.macAnswerButton(cb)
		return
	case dismissData:
		d.dismissButton(cb)
		return
	case fileOfferData:
		if len(parts) == 3 {
			d.fileOfferButton(cb, parts)
			return
		}
	case bookmarkCallback:
		if len(parts) == 3 {
			if id, ok := arg(1); ok && id > 0 {
				switch parts[2] {
				case bookmarkRemoveAction:
					d.bookmarkRemovePrompt(cb, id)
					return
				case bookmarkCancelAction:
					d.bookmarkRemoveCancel(cb, id)
					return
				}
			}
		}
	case "cf":
		d.controlButton(u.UpdateID, cb, parts[1:])
		return
	}
	d.answerCallback(cb.ID, "Unknown button.", false)
}

// resendButton is `🔁 Send again` on a "may not have arrived" notice: it
// works like /resend for that reply, and the button goes away.
func (d *daemon) resendButton(upd int64, cb *telegram.CallbackQuery, id int64) {
	th, ok := d.threadOfMessage(cb.Message)
	if !ok {
		d.answerCallback(cb.ID, "This topic is closed.", false)
		return
	}
	d.answerCallback(cb.ID, "", false)
	d.removeButtons(cb.Message.Chat.ID, cb.Message.MessageID)
	d.resend(th, upd, strconv.FormatInt(id, 10))
}

func (d *daemon) threadOfMessage(m *telegram.Message) (store.Thread, bool) {
	th, ok, err := d.st.ThreadByTopic(d.ctx, m.Chat.ID, m.MessageThreadID)
	return th, err == nil && ok && th.Status != store.ThreadClosed
}

// sendNowButton is `⚡ Send now` on the topic's waiting notice: it types the
// waiting messages of the topic without waiting, in order: the one the
// notice is on, and the user's own text behind it, up to the first agent
// command (a /model button, //compact) or shell command (!ls). That one
// still waits until the agent is idle, and so does what came after it, so
// the order stays; it gets the next notice.
func (d *daemon) sendNowButton(cb *telegram.CallbackQuery, id, limit int64) {
	th, ok := d.threadOfMessage(cb.Message)
	if !ok || !d.stillQueued(th.ID, id) {
		d.answerCallback(cb.ID, "That message was already handled.", false)
		return
	}
	if d.paused.Load() {
		d.answerCallback(cb.ID, "Typing is paused; use /unpause first.", false)
		return
	}
	if alerts, err := d.st.OpenAlerts(d.ctx, th.ID); err == nil && len(alerts) > 0 {
		d.answerCallback(cb.ID, "Answer the open prompt first.", false)
		return
	}
	eligible := d.sendNowEligibleCount(th.ID)
	if eligible == 0 {
		d.answerCallback(cb.ID, "Commands and prompt notes wait until the agent is idle.", false)
		return
	}
	n := 0
	for _, q := range d.waitingInbound(th.ID) {
		if !steerable(q) || n >= eligible || (limit > 0 && int64(n) >= limit) {
			break
		}
		d.actions[q.UpdateID] = inbound.ActSendNow
		n++
	}
	if n == 0 {
		d.answerCallback(cb.ID, "Commands and prompt notes wait until the agent is idle.", false)
		return
	}
	d.dirty[th.ID] = true
	delete(d.nextPrep, th.ID)
	if n > 1 {
		d.answerCallback(cb.ID, fmt.Sprintf("Sending %d messages…", n), false)
	} else {
		d.answerCallback(cb.ID, "Sending…", false)
	}
	d.removeButtons(cb.Message.Chat.ID, cb.Message.MessageID)
}

// waitingInbound is a topic's waiting messages, oldest first, not counting
// the parts that are being joined (core).
func (d *daemon) waitingInbound(threadID int64) []store.Inbound {
	qs, err := d.st.QueuedInbound(d.ctx, threadID)
	if err != nil {
		return nil
	}
	var out []store.Inbound
	for _, q := range qs {
		if _, joining := d.joining[q.UpdateID]; !joining {
			out = append(out, q)
		}
	}
	return out
}

// sendNowEligibleCount is the contiguous FIFO prefix that Send now may take.
// Do not offer it while typing is paused or a prompt is open; the delivery
// path checks those gates again immediately before typing.
func (d *daemon) sendNowEligibleCount(threadID int64) int {
	if d.paused.Load() {
		return 0
	}
	th, err := d.st.Thread(d.ctx, threadID)
	if err != nil || th.Status != store.ThreadLive {
		return 0
	}
	facts, _, err := d.baseFacts(d.ctx, th)
	if err != nil || !facts.PaneExists || facts.PromptOpen {
		return 0
	}
	n := 0
	for _, q := range d.waitingInbound(threadID) {
		if !steerable(q) {
			break
		}
		n++
	}
	return n
}

// waitingRows are the ids of a topic's waiting messages (waitingInbound).
func (d *daemon) waitingRows(threadID int64) []int64 {
	var out []int64
	for _, q := range d.waitingInbound(threadID) {
		out = append(out, q.UpdateID)
	}
	return out
}

// cancelButton is `✖ Cancel` on the topic's waiting notice: no waiting
// message of the topic is sent.
func (d *daemon) cancelButton(cb *telegram.CallbackQuery, id int64) {
	th, ok := d.threadOfMessage(cb.Message)
	if !ok || !d.stillQueued(th.ID, id) {
		d.answerCallback(cb.ID, "That message was already handled.", false)
		return
	}
	rows := d.waitingRows(th.ID)
	if !slices.Contains(rows, id) {
		d.answerCallback(cb.ID, "Could not confirm the queue. Check before sending again.", true)
		return
	}
	var cancelled []int64
	for _, q := range rows {
		if err := d.st.SetInboundState(d.ctx, q, store.InboundDone, reasonCancelled, d.now()); err != nil {
			d.log.Warn("cancel: state", "err", err)
			continue
		}
		cancelled = append(cancelled, q)
	}
	complete := len(cancelled) == len(rows)
	for _, q := range cancelled {
		if complete && q == id {
			d.keepWaitNotice(id)
		}
		d.controlTyped(q, false)
		d.forget(q)
		delete(d.extra, q)
	}
	if !complete {
		d.answerCallback(cb.ID, "Cancellation incomplete. Check the queue before sending again.", true)
		return
	}
	text := "✖ Cancelled"
	if len(rows) > 1 {
		text = fmt.Sprintf("✖ Cancelled %d messages", len(rows))
	}
	d.answerCallback(cb.ID, "Cancelled", false)
	chat, msg := cb.Message.Chat.ID, cb.Message.MessageID
	d.spawn(func() {
		_ = d.snd.Call(sender.PriorityEdit, func(ctx context.Context, tg *telegram.Client) error {
			_, err := tg.EditMessageText(telegram.WithSource(ctx, "wait_notice"), telegram.EditMessageTextParams{ChatID: chat, MessageID: msg, Text: text})
			return err
		})
	})
}

func escapef(format_ string, args ...any) string {
	return format.Escape(fmt.Sprintf(format_, args...))
}
