package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"rex-tg/internal/format"
	"rex-tg/internal/inbound"
	"rex-tg/internal/miniapp"
	"rex-tg/internal/sender"
	"rex-tg/internal/store"
	"rex-tg/internal/telegram"
)

// The keyboard's pages (Launch) and the Annotate page (Answers, SaveDraft,
// BotName). Current keyboard pages send notes through the page-bound action,
// with the current key and the owner's verified Tailscale login. The legacy
// web_app_data handler still accepts drafts from pages opened before this path.

var (
	_ miniapp.Launcher              = (*daemon)(nil)
	_ miniapp.ExactAnnotateLauncher = (*daemon)(nil)
	_ miniapp.Annotations           = (*daemon)(nil)
)

const (
	// annotBase moves the ids of the queued rows of sent notes into a range
	// that real update ids and the /at rows (schedBase) never reach.
	annotBase = int64(1) << 51
	// annotDraftMaxAge is how long a draft may wait for its send.
	annotDraftMaxAge = time.Hour
	annotDraftPrefix = "annot_draft:"
	// annotMaxDrafts caps the drafts that wait at once: the page's key can
	// make drafts, and each holds up to 16 KB.
	annotMaxDrafts = 20

	annotNotSent = "✍️ These notes were not sent: the draft is gone. Open Annotate and send them again."
)

// annotDraft is notes that the page saved and the owner has not sent yet,
// for one topic and the session it showed.
type annotDraft struct {
	Thread int64  `json:"thread"`
	Conv   int64  `json:"conv"`
	Text   string `json:"text"`
	At     int64  `json:"at"`
}

func draftFresh(dr annotDraft, now time.Time) bool {
	age := now.Sub(time.Unix(dr.At, 0))
	return age >= 0 && age <= annotDraftMaxAge
}

// ---- Launch ----

// annotateCommand opens the same topic page from an inline Web App button.
// The inline launch uses signed Telegram data, not the reply keyboard's key.
func (d *daemon) annotateCommand(chat, topic int64) {
	if !d.miniAppReady() || topic == 0 {
		d.say(chat, topic, annotateText, nil)
		return
	}
	th, ok, err := d.st.ThreadByTopic(d.ctx, chat, topic)
	if err != nil || !ok || th.Status == store.ThreadClosed {
		d.say(chat, topic, annotateText, nil)
		return
	}
	launch := d.Launch(d.ctx, miniapp.ViewAnnotate, th.ID)
	if launch.Page == "" {
		d.say(chat, topic, annotateText, nil)
		return
	}
	markup := &telegram.InlineKeyboardMarkup{InlineKeyboard: [][]telegram.InlineKeyboardButton{{
		{Text: "✍️ Open Annotate", WebApp: &telegram.WebAppInfo{URL: miniAppURL(d.cfg.MiniApp.URL, launch.Page)}},
	}}}
	d.say(chat, topic, "Open Annotate for this topic.", markup)
}

// storedOwnerChat is the paired owner's chat from the store, or 0 while
// nobody is paired. Launch and the picker run on any goroutine, so they
// read the store rather than the core's cached owner.
func (d *daemon) storedOwnerChat(ctx context.Context) int64 {
	v, ok, err := d.st.Get(ctx, "owner_chat_id")
	if err != nil || !ok {
		return 0
	}
	n, _ := strconv.ParseInt(v, 10, 64)
	return n
}

// ownerTopic reports whether th is a topic of the paired owner's chat.
// Topics of a previous owner stay open after unpair; they are never a
// destination for the new owner's pages, notes, or templates, because
// the sent-note copy would go to the revoked chat.
func (d *daemon) ownerTopic(ctx context.Context, th store.Thread) bool {
	chat := d.storedOwnerChat(ctx)
	return chat != 0 && th.ChatID == chat
}

// Launch returns the page that a keyboard button opens (any goroutine). It
// sends nothing to the chat.
func (d *daemon) LaunchAnnotateExact(ctx context.Context, thread, conv int64) (miniapp.LaunchResult, error) {
	if !d.miniAppServerReady() {
		return miniapp.LaunchResult{Error: "The Mini App is not ready."}, nil
	}
	th, session, ok, err := d.st.CurrentTopicConversation(ctx, thread, conv)
	if err != nil {
		return miniapp.LaunchResult{}, err
	}
	if !ok || !d.ownerTopic(ctx, th) {
		return miniapp.LaunchResult{}, miniapp.ErrStaleAnnotateBinding
	}
	return d.annotatePage(th, session), nil
}

func (d *daemon) annotatePage(th store.Thread, conv store.Conversation) miniapp.LaunchResult {
	id, err := d.livePageOf(miniapp.Page{
		Kind: miniapp.KindAnnotate, Title: "✍️ " + topicShownName(th) + " · " + sessionLabel(conv),
		Thread: th.ID, Conv: conv.ID, Dir: conv.CWD,
	}, fmt.Sprintf("conv:%d", conv.ID))
	if err != nil {
		return miniapp.LaunchResult{Error: "Could not open Annotate."}
	}
	return miniapp.LaunchResult{Page: id}
}

func (d *daemon) Launch(ctx context.Context, view string, thread int64) miniapp.LaunchResult {
	fail := func(s string) miniapp.LaunchResult { return miniapp.LaunchResult{Error: s} }
	if !d.miniAppServerReady() {
		return fail("The Mini App is not ready.")
	}
	switch view {
	case miniapp.ViewPanel:
		id, err := d.livePage(miniapp.KindControl, 0, "main", "rex-tg", "")
		if err != nil {
			return fail("Could not open the control panel.")
		}
		return miniapp.LaunchResult{Page: id}
	case miniapp.ViewBookmarks:
		id, err := d.livePage(miniapp.KindBookmarks, 0, "global", "🔖 Bookmarks", "")
		if err != nil {
			return fail("Could not open Bookmarks.")
		}
		return miniapp.LaunchResult{Page: id}
	case miniapp.ViewScreen, miniapp.ViewConfig, miniapp.ViewAnnotate, miniapp.ViewTemplates:
	case miniapp.ViewProject:
		if !d.cfg.MiniApp.Files && !d.cfg.MiniApp.Changes {
			return fail("Files and Changes are both off in the Mini App settings.")
		}
	case miniapp.ViewFiles:
		if !d.cfg.MiniApp.Files {
			return fail("The file browser is off ([miniapp] files).")
		}
	case miniapp.ViewChanges:
		if !d.cfg.MiniApp.Changes {
			return fail("The changes view is off ([miniapp] changes).")
		}
	default:
		return fail("Unknown page.")
	}
	var th store.Thread
	if thread != 0 {
		// Only the paired owner's topics are destinations: a direct
		// thread id for a previous owner's topic falls back to the
		// picker, which lists only the owner's topics.
		if t, err := d.st.Thread(ctx, thread); err == nil && t.Status != store.ThreadClosed && d.ownerTopic(ctx, t) {
			th = t
		}
	}
	if th.ID == 0 {
		if view == miniapp.ViewConfig {
			return fail("Open Config from a linked topic.")
		}
		return d.pickTopic(ctx)
	}
	switch view {
	case miniapp.ViewScreen:
		id, err := d.screenPage(th)
		if err != nil {
			return fail("Could not open the live screen.")
		}
		return miniapp.LaunchResult{Page: id}
	case miniapp.ViewConfig:
		conv, err := d.st.Conversation(ctx, th.CurrentConversationID)
		if th.CurrentConversationID == 0 || err != nil || conv.ThreadID != th.ID {
			return fail("This topic has no agent session yet.")
		}
		if _, err := d.State(ctx, th.ID, conv.ID); err != nil {
			return fail("This agent has no model or effort settings.")
		}
		title := "⚙️ Config · " + topicShownName(th)
		id, err := d.livePageOf(miniapp.Page{Kind: miniapp.KindConfig, Title: title, Thread: th.ID, Conv: conv.ID}, fmt.Sprintf("conv:%d", conv.ID))
		if err != nil {
			return fail("Could not open Config.")
		}
		return miniapp.LaunchResult{Page: id}
	case miniapp.ViewAnnotate:
		// One page per topic and session: it shows only the answers of
		// the session the topic is in now, and names both.
		conv, err := d.st.Conversation(ctx, th.CurrentConversationID)
		if th.CurrentConversationID == 0 || err != nil {
			return fail("This topic has no agent session yet.")
		}
		return d.annotatePage(th, conv)
	case miniapp.ViewTemplates:
		conv, err := d.st.Conversation(ctx, th.CurrentConversationID)
		if th.CurrentConversationID == 0 || err != nil {
			return fail("This topic has no agent session yet.")
		}
		title := "🧩 Templates · " + topicShownName(th)
		id, err := d.livePageOf(miniapp.Page{Kind: miniapp.KindTemplates, Title: title, Thread: th.ID, Conv: conv.ID}, fmt.Sprintf("conv:%d", conv.ID))
		if err != nil {
			return fail("Could not open Templates.")
		}
		return miniapp.LaunchResult{Page: id}
	}
	conv, err := d.st.Conversation(ctx, th.CurrentConversationID)
	if err != nil || conv.CWD == "" {
		return fail("This agent has no folder yet.")
	}
	gctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var id string
	if view == miniapp.ViewFiles {
		id, err = d.filesPage(gctx, th, conv.CWD)
	} else if view == miniapp.ViewProject {
		root := conv.CWD
		if top, ok := d.repoTop(gctx, root); ok {
			root = top
		}
		id, err = d.projectPage(th, root, conv.ID)
	} else {
		top, ok := d.repoTop(gctx, conv.CWD)
		if !ok {
			return fail(d.tildePath(conv.CWD) + " is not in a git repository, so there are no changes to show.")
		}
		id, err = d.changesPage(th, top)
	}
	if err != nil {
		return fail("Could not open the page.")
	}
	return miniapp.LaunchResult{Page: id}
}

// sessionLabel names an agent session on the Annotate page: its title, or
// the start of its id.
func sessionLabel(c store.Conversation) string {
	if t := strings.TrimSpace(c.Title); t != "" {
		return format.Truncate(format.Redact(t), 40)
	}
	id := c.NativeID
	if len(id) > 8 {
		id = id[:8]
	}
	return "session " + id
}

// sessionKeyPrefix is how the event keys of a session's posts start:
// "<runtime>:<session id>", then ":" (agents.Key) or "@" (agents.FallbackKey).
func sessionKeyPrefix(c store.Conversation) string {
	return string(c.Runtime) + ":" + c.NativeID
}

// topicShownName is a topic's name as the panel shows it.
func topicShownName(th store.Thread) string {
	return format.Redact(strings.TrimPrefix(th.Name, offlineMark))
}

// pickTopic lists the paired owner's topics to pick from, live ones
// first. A previous owner's topics stay open after unpair; offering one
// would let the new owner's notes or template copy to the revoked chat.
func (d *daemon) pickTopic(ctx context.Context) miniapp.LaunchResult {
	ths, err := d.st.Threads(ctx, store.ThreadLive, store.ThreadOffline)
	chat := d.storedOwnerChat(ctx)
	pick := make([]miniapp.TopicPick, 0, len(ths))
	for _, th := range ths {
		if chat == 0 || th.ChatID != chat {
			continue
		}
		pick = append(pick, miniapp.TopicPick{Thread: th.ID, Name: topicShownName(th), Live: th.Status == store.ThreadLive})
	}
	if err != nil || len(pick) == 0 {
		return miniapp.LaunchResult{Error: "There is no topic yet. Open an agent first."}
	}
	slices.SortStableFunc(pick, func(a, b miniapp.TopicPick) int {
		switch {
		case a.Live && !b.Live:
			return -1
		case !a.Live && b.Live:
			return 1
		}
		return 0
	})
	return miniapp.LaunchResult{Pick: pick}
}

// ---- Annotations ----

// BotName is the bot's username (set before the Mini App starts).
func (d *daemon) BotName() string { return d.botUser }

// Answers returns the agent's answers in a topic, newest first (any
// goroutine): n older than the outbox item before (0: the newest), and
// whether older ones exist.
func (d *daemon) Answers(ctx context.Context, thread, conv, before int64, n int) ([]miniapp.AnswerItem, bool, error) {
	if n <= 0 || conv <= 0 {
		return nil, false, nil // a page from before sessions counted: nothing to show
	}
	c, err := d.st.Conversation(ctx, conv)
	if err != nil {
		return nil, false, err
	}
	if c.ThreadID != thread || c.NativeID == "" {
		return nil, false, nil // not this topic's session
	}
	session := sessionKeyPrefix(c)
	var items []miniapp.AnswerItem
	cursor := before
	for {
		rows, err := d.st.AnswersBefore(ctx, thread, cursor, 2*n+2, session)
		if err != nil {
			return nil, false, err
		}
		for _, r := range rows {
			cursor = r.ID
			md, plain, ok := answerSource(r, func(key string) (string, bool) { return d.answerPageText(thread, key) })
			if !ok {
				continue
			}
			item := miniapp.AnswerItem{ID: r.ID, At: r.CreatedAt, Markdown: md, Plain: plain}
			if part, ok := answerBookmarkPart(r); ok {
				chatID := d.kvInt("owner_chat_id")
				if chatID > 0 && part.ChatID == chatID {
					item.Bookmarkable = true
					item.Bookmarked, err = answerBookmarked(ctx, d.st, r, chatID)
					if err != nil {
						return nil, false, err
					}
				}
			}
			items = append(items, item)
			if len(items) > n {
				return items[:n], true, nil
			}
		}
		if len(rows) < 2*n+2 {
			return items, false, nil
		}
	}
}

// BookmarkAnswer saves an answer's full redacted snapshot from the page's
// bound topic and session. Repeating the request is idempotent.
func (d *daemon) BookmarkAnswer(ctx context.Context, thread, conv, answerID int64) (miniapp.AnswerBookmarkResult, error) {
	if thread <= 0 || conv <= 0 || answerID <= 0 {
		return miniapp.AnswerBookmarkResult{}, nil
	}
	c, err := d.st.Conversation(ctx, conv)
	if errors.Is(err, store.ErrNotFound) {
		return miniapp.AnswerBookmarkResult{}, nil
	}
	if err != nil {
		return miniapp.AnswerBookmarkResult{}, err
	}
	if c.ThreadID != thread || c.NativeID == "" {
		return miniapp.AnswerBookmarkResult{}, nil
	}
	row, err := d.st.OutboxRow(ctx, answerID)
	if errors.Is(err, store.ErrNotFound) {
		return miniapp.AnswerBookmarkResult{}, nil
	}
	if err != nil {
		return miniapp.AnswerBookmarkResult{}, err
	}
	if row.ThreadID != thread || (row.Kind != "answer" && row.Kind != "backfill") || !outboxKeyBelongsToSession(row.Key, sessionKeyPrefix(c)) {
		return miniapp.AnswerBookmarkResult{}, nil
	}
	part, ok := answerBookmarkPart(row)
	chatID := d.kvInt("owner_chat_id")
	if !ok || chatID <= 0 || part.ChatID != chatID {
		return miniapp.AnswerBookmarkResult{}, nil
	}
	if _, _, ok := answerSource(row, func(key string) (string, bool) { return d.answerPageText(thread, key) }); !ok {
		return miniapp.AnswerBookmarkResult{}, nil
	}
	if saved, err := answerBookmarked(ctx, d.st, row, chatID); err != nil {
		return miniapp.AnswerBookmarkResult{}, err
	} else if saved {
		return miniapp.AnswerBookmarkResult{Saved: true}, nil
	}
	at := row.SentAt
	if at.IsZero() {
		at = row.CreatedAt
	}
	target := &telegram.Message{
		MessageID: part.TGMessageID, MessageThreadID: part.MessageThreadID,
		Date: at.Unix(), Chat: telegram.Chat{ID: chatID},
	}
	bookmark, _, err := d.bookmarkForMessage(ctx, chatID, part.MessageThreadID, target, &row)
	if err != nil {
		return miniapp.AnswerBookmarkResult{}, err
	}
	created, err := d.st.InsertBookmark(ctx, bookmark)
	if err != nil {
		return miniapp.AnswerBookmarkResult{}, err
	}
	result := miniapp.AnswerBookmarkResult{Saved: created, Created: created}
	if !created {
		result.Saved, err = d.st.BookmarkExists(ctx, chatID, part.TGMessageID)
		if err != nil {
			return miniapp.AnswerBookmarkResult{}, err
		}
	}
	return result, nil
}

// answerBookmarkParts lists sent text parts that can represent an answer
// bookmark. It matches the answer parts that can carry inline markup.
func answerBookmarkParts(row store.OutboxRow) []store.Part {
	var out []store.Part
	for _, part := range row.Parts {
		if part.State != store.OutboxSent || part.TGMessageID <= 0 {
			continue
		}
		switch part.Format {
		case store.FormatHTML, store.FormatPlain, store.FormatRich:
		case store.FormatDocument:
			if !strings.EqualFold(part.Filename, "answer.md") {
				continue
			}
		default:
			continue
		}
		out = append(out, part)
	}
	return out
}

// answerBookmarkPart returns the newest sent text part that can represent an
// answer bookmark.
func answerBookmarkPart(row store.OutboxRow) (store.Part, bool) {
	parts := answerBookmarkParts(row)
	if len(parts) == 0 {
		return store.Part{}, false
	}
	return parts[len(parts)-1], true
}

func answerBookmarked(ctx context.Context, st *store.Store, row store.OutboxRow, chatID int64) (bool, error) {
	for _, part := range row.Parts {
		if part.State != store.OutboxSent || part.TGMessageID <= 0 || part.ChatID != chatID {
			continue
		}
		exists, err := st.BookmarkExists(ctx, chatID, part.TGMessageID)
		if err != nil || exists {
			return exists, err
		}
	}
	return false, nil
}

func outboxKeyBelongsToSession(key, session string) bool {
	if key == "" || session == "" {
		return false
	}
	for _, prefix := range []string{session, "backfill:" + session, "held:" + session} {
		for _, sep := range []string{":", "@"} {
			if strings.HasPrefix(key, prefix+sep) {
				return true
			}
		}
	}
	return false
}

// answerPageText is the whole text of a long answer, while its page exists.
func (d *daemon) answerPageText(thread int64, key string) (string, bool) {
	id, ok, err := d.st.Get(d.ctx, pageForKey(thread, miniapp.KindAnswer, key))
	if err != nil || !ok {
		return "", false
	}
	p, ok := loadPage(d.st, id)
	if !ok || p.Kind != miniapp.KindAnswer || strings.TrimSpace(p.Text) == "" {
		return "", false
	}
	return p.Text, true
}

// answerSource picks the text of an answer: the page's Markdown of a long
// answer, else its rich and Markdown document parts, else its HTML and plain
// parts as plain text. Images and failed parts do not count. ok is false when
// nothing is left.
func answerSource(r store.OutboxRow, page func(key string) (string, bool)) (md string, plain, ok bool) {
	if r.Kind == "answer" {
		if t, found := page(r.Key); found {
			return t, false, true
		}
	}
	var marks, plains []string
	for _, p := range r.Parts {
		if p.State == "failed" {
			continue
		}
		switch {
		case p.Format == store.FormatRich:
			marks = append(marks, p.Content)
		case p.Format == store.FormatDocument && strings.EqualFold(path.Ext(p.Filename), ".md"):
			marks = append(marks, p.Content)
		case p.Format == store.FormatHTML:
			plains = append(plains, sender.PlainFromHTML(p.Content))
		case p.Format == store.FormatPlain:
			plains = append(plains, p.Content)
		}
	}
	if t := strings.TrimSpace(strings.Join(marks, "\n\n")); t != "" {
		return t, false, true
	}
	if t := strings.TrimSpace(strings.Join(plains, "\n\n")); t != "" {
		return t, true, true
	}
	return "", false, false
}

// SaveDraft keeps notes until the owner sends them through Telegram (any
// goroutine). The draft alone sends nothing.
func (d *daemon) SaveDraft(ctx context.Context, thread, conv int64, text string) (string, error) {
	if strings.TrimSpace(text) == "" {
		return "", errors.New("no text")
	}
	th, err := d.st.Thread(ctx, thread)
	if err != nil || th.Status == store.ThreadClosed || !d.ownerTopic(ctx, th) {
		return "", errors.New("no such topic")
	}
	if conv <= 0 || th.CurrentConversationID != conv {
		return "", errors.New("the topic is in another session")
	}
	if keys, err := d.st.KeysWithPrefix(ctx, annotDraftPrefix); err != nil {
		return "", err
	} else if len(keys) >= annotMaxDrafts {
		d.pruneDrafts(d.now())
		if keys, err = d.st.KeysWithPrefix(ctx, annotDraftPrefix); err != nil || len(keys) >= annotMaxDrafts {
			return "", errors.New("too many drafts wait")
		}
	}
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	id := hex.EncodeToString(b[:])
	v, err := json.Marshal(annotDraft{Thread: thread, Conv: conv, Text: text, At: d.now().Unix()})
	if err != nil {
		return "", err
	}
	if err := d.st.Set(ctx, annotDraftPrefix+id, string(v)); err != nil {
		return "", err
	}
	return id, nil
}

// pruneDrafts drops the drafts older than an hour (housekeeping, a worker).
func (d *daemon) pruneDrafts(now time.Time) {
	keys, err := d.st.KeysWithPrefix(d.ctx, annotDraftPrefix)
	if err != nil {
		return
	}
	for _, k := range keys {
		v, ok, err := d.st.Get(d.ctx, k)
		if err != nil || !ok {
			continue
		}
		var dr annotDraft
		if json.Unmarshal([]byte(v), &dr) != nil || !draftFresh(dr, now) {
			_ = d.st.Delete(d.ctx, k)
		}
	}
}

// ---- Sending the notes ----

// annotateData is the data of the page's sendData.
type annotateData struct {
	V int    `json:"v"`
	A string `json:"a"`
	D string `json:"d"`
}

// parseAnnotateData reads the data that Annotate's "Send to agent" sends:
// {"v":1,"a":"annotate","d":"<draft id>"}.
func parseAnnotateData(s string) (draft string, ok bool) {
	var a annotateData
	if len(s) > 4096 || json.Unmarshal([]byte(s), &a) != nil {
		return "", false
	}
	if a.V != 1 || a.A != "annotate" || len(a.D) != 24 {
		return "", false
	}
	if _, err := hex.DecodeString(a.D); err != nil {
		return "", false
	}
	return a.D, true
}

// annotRowID is the update id of the queued row for a draft's text, or for
// the notes of an act (OpNotes). It comes from the first 12 hex digits of
// that id, so the same draft or act is queued at most once: a second try
// finds the row already there (InsertInbound).
func annotRowID(id string) int64 {
	b, _ := hex.DecodeString(id[:min(12, len(id))])
	var n int64
	for _, c := range b[:min(6, len(b))] {
		n = n<<8 | int64(c)
	}
	return annotBase + n
}

// webAppData handles a message that carries a Mini App's data, from the
// owner (core). The text of the draft goes to the agent like /at's text, at
// most once, and is never lost without a word:
//   - the text is queued first, as the row annotRowID(draft): a second try
//     (the update fetched again after a stop) finds the row and adds none;
//   - then the update is recorded, and the draft deleted;
//   - a draft that is gone but whose row exists was sent: only the note
//     (at most once, by its key) follows.
//
// The message itself is never typed.
func (d *daemon) webAppData(u telegram.Update, m *telegram.Message) {
	id, ok := parseAnnotateData(m.WebAppData.Data)
	if !ok {
		if d.recorded(u, m, "other", "", 0, store.InboundDone) {
			d.log.Info("web app data dropped: not annotate data", "update", u.UpdateID)
		}
		return
	}
	row := annotRowID(id)
	var dr annotDraft
	found := false
	v, has, err := d.st.Get(d.ctx, annotDraftPrefix+id)
	if err != nil {
		d.storeErr = err
		return // fetched again
	}
	if has {
		found = json.Unmarshal([]byte(v), &dr) == nil
	}
	if !found {
		// Sent before a stop? Then its row is there, and only the note may
		// be missing (the note's key keeps it to one).
		if in, ok, err := d.st.InboundByID(d.ctx, -row); err == nil && ok {
			if _, err := d.record(u, m, "annotate", id, in.ThreadID, store.InboundDone); err != nil {
				d.storeErr = err
				return
			}
			d.annotSent(in.ThreadID, id, in.Body)
			return
		}
		if d.recorded(u, m, "annotate", id, 0, store.InboundDone) {
			d.annotNotSent(u, m, store.Thread{}, false)
		}
		return
	}
	th, err := d.st.Thread(d.ctx, dr.Thread)
	known := err == nil && th.Status != store.ThreadClosed
	if !known || !draftFresh(dr, d.now()) {
		if d.recorded(u, m, "annotate", id, dr.Thread, store.InboundDone) {
			_ = d.st.Delete(d.ctx, annotDraftPrefix+id)
			d.annotNotSent(u, m, th, known)
		}
		return
	}
	// The notes go only to the agent session that the page showed, and only
	// from its own topic: a keyboard that Telegram shares across topics
	// may have opened another topic's page.
	if why := d.annotWrongPlace(m, th, dr); why != "" {
		if d.recorded(u, m, "annotate", id, dr.Thread, store.InboundDone) {
			_ = d.st.Delete(d.ctx, annotDraftPrefix+id)
			d.log.Info("annotate: notes not sent", "thread", th.ID, "why", why)
			d.say(m.Chat.ID, m.MessageThreadID, why, nil)
		}
		return
	}
	if !d.queueText(th.ID, row, 0, dr.Text, "text", inbound.ActText) {
		return // the store failed: the update is fetched again
	}
	// Recorded now, or already by a run that stopped before the draft was
	// deleted: either way the row is queued once, and the rest is finished.
	_, err = d.record(u, m, "annotate", id, th.ID, store.InboundDone)
	if err != nil {
		d.storeErr = err
		return // fetched again; the row is there already
	}
	_ = d.st.Delete(d.ctx, annotDraftPrefix+id)
	d.annotSent(th.ID, id, dr.Text)
}

// annotWrongPlace says why notes must not go to th's agent, or "": the
// topic is in another session than the page showed, or the notes came from
// another agent's topic. Notes sent from the main chat (where the buttons
// ask which topic) are fine.
func (d *daemon) annotWrongPlace(m *telegram.Message, th store.Thread, dr annotDraft) string {
	if th.ChatID != d.ownerChat {
		return "✍️ Not sent: this topic belongs to a previous paired account. Open ✍️ Annotate from one of your own topics."
	}
	if dr.Conv <= 0 || th.CurrentConversationID != dr.Conv {
		return "✍️ Not sent: the agent in " + format.Escape(topicShownName(th)) + " is in another session now. Open ✍️ Annotate again; it shows the new session."
	}
	if m.MessageThreadID != 0 {
		if from, ok, err := d.st.ThreadByTopic(d.ctx, m.Chat.ID, m.MessageThreadID); err == nil && ok && from.ID != th.ID && from.Status != store.ThreadClosed {
			return "✍️ Not sent: these notes are for " + format.Escape(topicShownName(th)) + ", but they came from this topic. Send /help here for this topic's buttons, then open ✍️ Annotate again."
		}
	}
	return ""
}

// annotSent posts the silent note that the notes went to the agent, once per
// draft. The note copies the text into the topic, so it goes only to a
// topic of the paired owner's chat, never to a previous owner's.
func (d *daemon) annotSent(thread int64, draft, text string) {
	if th, err := d.st.Thread(d.ctx, thread); err != nil || th.ChatID != d.ownerChat {
		return
	}
	d.enqueue(store.OutboxItem{
		ThreadID: thread, Key: "annot:" + draft, Kind: "notice", Silent: true,
		Parts: []store.PartContent{{Content: annotSentNote(text), Format: store.FormatHTML}},
	})
}

// annotNotSent says that the notes were not sent: in the draft's topic when
// it is known, else where the data came from.
func (d *daemon) annotNotSent(u telegram.Update, m *telegram.Message, th store.Thread, known bool) {
	if known {
		d.notice(th.ID, fmt.Sprintf("annot-gone:%d", u.UpdateID), annotNotSent)
		return
	}
	d.say(m.Chat.ID, m.MessageThreadID, annotNotSent, nil)
}

// annotSentNote is the silent note in the topic: the text in an expandable
// quote, cut to fit one message.
func annotSentNote(text string) string {
	const head = "✍️ Notes sent to the agent\n<blockquote expandable>"
	const tail = "</blockquote>"
	room := 4096 - len(head) - len(tail)
	body := format.Escape(text)
	if len(body) <= room {
		return head + body + tail
	}
	r := []rune(text)
	n := min(len(r), room)
	for n > 0 {
		body = format.Escape(string(r[:n])) + "…"
		if len(body) <= room {
			break
		}
		n = n * 9 / 10
	}
	return head + body + tail
}
