// Package miniapp serves rex-tg's Telegram Mini App: pages that are too big
// for a chat message, such as an agent's long answer or the changes of a
// turn, the live screen of a topic's pane, the files of its folder, the
// changes of its repository, global bookmarks, and the control panel
// (control.go). The daemon keeps the pages and reads the screens; this package
// checks who asks and renders them.
//
// Mini App API requests carry either Telegram-signed init data or the current
// keyboard key. External Bookmarks, Whole answers, and HTML, video, and PDF
// previews instead check the owner's Tailscale login and never accept the Mini
// App key in their URLs. Keyboard-key Annotate sends and bookmark writes
// additionally require the owner's verified Tailscale login. The page shell
// itself holds no data.
package miniapp

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"

	"rex-tg/internal/metrics"
)

// Page is what the Mini App shows.
type Page struct {
	InitialFile string `json:"initial_file,omitempty"` // a path relative to the Files browser root
	Kind        string `json:"kind"`                   // answer, diff, screen, files, changes, project, control, config, annotate, templates, or bookmarks
	Title       string `json:"title"`                  // a short title
	Text        string `json:"text"`                   // Markdown (an answer) or a unified diff
	Thread      int64  `json:"thread,omitempty"`       // the topic of a topic-bound page
	Dir         string `json:"dir,omitempty"`          // the folder of a files, changes, project, answer, or Annotate page
	// Conv is the agent session (conversation) bound to a Config, Project,
	// Annotate, Templates, or answer page. Reads and actions stay on that session.
	Conv int64     `json:"conv,omitempty"`
	At   time.Time `json:"at"`
}

// Kinds of pages.
const (
	KindAnswer = "answer"
	KindDiff   = "diff"
	KindScreen = "screen" // the live screen of a topic's pane
	KindFiles  = "files"  // the files of a folder
	// KindChanges is the changes of a repository, read when the page asks.
	KindChanges = "changes"
	// KindProject combines the files and changes views for one topic.
	KindProject = "project"
)

// Screen is what the live screen shows: the pane's text, or why there is
// none (Error).
type Screen struct {
	Text  string `json:"text,omitempty"`
	VT    string `json:"vt,omitempty"` // the same lines with their colors (SGR sequences only); "" for none
	At    string `json:"at,omitempty"` // when it was read, "15:04:05"
	Error string `json:"error,omitempty"`
}

const (
	externalBookmarksHeader = "X-Rex-External-Bookmarks"
	externalAnswerHeader    = "X-Rex-External-Answer"
	telegramWebAppScript    = `<script src="https://telegram.org/js/telegram-web-app.js"></script>`
)

// maxSkew is how far in the future a signature's time may be (clocks differ).
const maxSkew = 5 * time.Minute

// MaxAge is how old a signed request may be. Telegram signs the init data
// when the Mini App opens; a page that stays open longer asks again.
const MaxAge = 24 * time.Hour

// Server serves the Mini App.
type Server struct {
	secret        []byte       // HMAC key from the bot token
	owner         func() int64 // the paired owner's user id (0: none)
	load          func(id string) (Page, bool)
	screen        func(Page) Screen    // nil: no live screen
	files         func() bool          // whether the file browser is on (nil: off)
	changes       func() bool          // whether the changes view is on (nil: off)
	turn          func(Page) TurnRange // the last turn of a changes page's topic (nil: none)
	redact        func(string) string  // cleans a file's text before it is shown
	control       Control              // the control panel (nil: off)
	home          string               // where the control panel's folder explorer starts
	launch        Launcher             // the keyboard buttons' pages (nil: off)
	keyOK         func(string) bool    // checks the keyboard's key (nil: no key works)
	annot         Annotations          // the Annotate page (nil: off)
	config        Configurator         // topic/session settings (nil: off)
	templates     TemplateRepository   // shared message templates (nil: off)
	bookmarks     Bookmarks            // global saved messages (nil: off)
	dashboard     func(context.Context, string, string) (metrics.Report, error)
	tailnet       bool          // refuse a request that did not come from the tailnet
	logins        Logins        // allowed Tailscale logins (nil: no identity checks)
	reads         reads         // folder and file reads that may wait for macOS (slowread.go)
	wait          time.Duration // how long a request waits for such a read
	now           func() time.Time
	log           *slog.Logger
	localMu       sync.Mutex
	localTickets  map[string]time.Time
	localSessions map[string]time.Time
	// refusedAt is when a refusal was last logged: the address is public,
	// so refusals are logged at most once a minute.
	refusedAt atomic.Int64
	refused   atomic.Int64 // refusals since that log line
}

// New makes a server. botToken is used only to derive the key that checks
// Telegram's signature; it is not kept.
func New(botToken string, owner func() int64, load func(string) (Page, bool), log *slog.Logger) *Server {
	return NewWithSecret(Secret(botToken), owner, load, log)
}

// NewWithSecret makes a server from the key that Secret derives, so the
// caller need not keep the token.
func NewWithSecret(secret []byte, owner func() int64, load func(string) (Page, bool), log *slog.Logger) *Server {
	return &Server{
		secret: secret, owner: owner, load: load, wait: slowRead, now: time.Now, log: log,
		localTickets: make(map[string]time.Time), localSessions: make(map[string]time.Time),
	}
}

// WithScreen turns on the live screen: read returns the screen of a screen
// page's topic. It is called for each refresh of an open page.
func (s *Server) WithScreen(read func(Page) Screen) *Server {
	s.screen = read
	return s
}

// WithFiles turns on the file browser while on() is true. redact cleans a
// file's text before it is shown.
func (s *Server) WithFiles(on func() bool, redact func(string) string) *Server {
	s.files, s.redact = on, redact
	return s
}

// WithChanges turns on the changes view while on() is true. redact cleans
// a diff before it is shown. turn returns the last turn of a page's topic
// (nil: no BaseTurn).
func (s *Server) WithChanges(on func() bool, redact func(string) string, turn func(Page) TurnRange) *Server {
	s.changes, s.redact, s.turn = on, redact, turn
	return s
}

// WithLaunch turns on the keyboard buttons' pages (launch.go). keyOK checks
// the key that a button's address carries; it authorizes reads and validated
// control-panel actions. Annotate sends and answer bookmarks require a verified
// owner Tailscale login.
func (s *Server) WithLaunch(l Launcher, keyOK func(string) bool) *Server {
	s.launch, s.keyOK = l, keyOK
	return s
}

// WithAnnotate turns on the Annotate page (annotate.go).
func (s *Server) WithAnnotate(a Annotations) *Server {
	s.annot = a
	return s
}

// WithTailnetOnly makes the server answer only requests that came through
// "tailscale serve" from a device of the tailnet: they carry the
// Tailscale-User-Login header, which Tailscale sets itself and removes when
// a client sends it. Funnel (public) requests carry Tailscale-Funnel-Request
// and no identity, so they are refused.
func (s *Server) WithTailnetOnly(on bool) *Server {
	s.tailnet = on
	return s
}

// Logins decides which Tailscale logins may open pages with the buttons'
// key, so that in a shared tailnet another person's device cannot use a key
// that leaked (the daemon keeps them). It also authorizes external bookmarks,
// Whole answers, HTML, video, and PDF previews without putting the key in the URL.
// Used with WithTailnetOnly.
type Logins interface {
	// Owner notes a login whose request carried the owner's own Telegram
	// signature: that login is the owner's.
	Owner(login string)
	// KeyLoginOK tells whether a request with key may come from login. It
	// checks the key again, together with the logins, so a /rekey between
	// the two checks cannot let an old key teach a login.
	KeyLoginOK(key, login string) bool
	// OwnerLoginOK checks a Tailscale identity learned by normal Mini App
	// authentication or explicitly configured. It never learns a login here.
	OwnerLoginOK(login string) bool
}

// WithLogins checks owner Tailscale identities for button-key requests and
// external bookmarks, Whole answers, HTML, video, and PDF previews.
func (s *Server) WithLogins(l Logins) *Server {
	s.logins = l
	return s
}

// tailnetLogin is the Tailscale login that tailscale serve put on r.
func tailnetLogin(r *http.Request) string {
	return strings.TrimSpace(r.Header.Get("Tailscale-User-Login"))
}

// fromTailnet tells whether r came through tailscale serve from a user's
// device in the tailnet.
func fromTailnet(r *http.Request) bool {
	return r.Header.Get("Tailscale-Funnel-Request") == "" && strings.TrimSpace(r.Header.Get("Tailscale-User-Login")) != ""
}

// Secret is the key that checks a Mini App's init data: HMAC-SHA256 of the
// bot token with the key "WebAppData" (Telegram's rule).
func Secret(botToken string) []byte {
	m := hmac.New(sha256.New, []byte("WebAppData"))
	m.Write([]byte(botToken))
	return m.Sum(nil)
}

// Errors of CheckInitData.
var (
	ErrNoSignature  = errors.New("miniapp: no signature")
	ErrBadSignature = errors.New("miniapp: bad signature")
	ErrTooOld       = errors.New("miniapp: signed too long ago")
	ErrNoUser       = errors.New("miniapp: no user")
)

// CheckInitData checks Telegram's signature on a Mini App's init data and
// returns the user it was signed for.
func CheckInitData(raw string, secret []byte, now time.Time, maxAge time.Duration) (int64, error) {
	vals, err := url.ParseQuery(raw)
	if err != nil {
		return 0, ErrBadSignature
	}
	got := vals.Get("hash")
	if got == "" {
		return 0, ErrNoSignature
	}
	keys := make([]string, 0, len(vals))
	for k := range vals {
		if k != "hash" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	lines := make([]string, 0, len(keys))
	for _, k := range keys {
		lines = append(lines, k+"="+vals.Get(k))
	}
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(strings.Join(lines, "\n")))
	want := hex.EncodeToString(m.Sum(nil))
	if !hmac.Equal([]byte(got), []byte(want)) {
		return 0, ErrBadSignature
	}
	at, err := strconv.ParseInt(vals.Get("auth_date"), 10, 64)
	if err != nil || now.Sub(time.Unix(at, 0)) > maxAge || time.Unix(at, 0).Sub(now) > maxSkew {
		return 0, ErrTooOld
	}
	var u struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal([]byte(vals.Get("user")), &u); err != nil || u.ID == 0 {
		return 0, ErrNoUser
	}
	return u.ID, nil
}

//go:embed app.html
var appHTML []byte

//go:embed app.js
var appJS []byte

// xterm.js draws the live screen; Mermaid renders fenced diagrams
// (third_party/README.md).
var (
	//go:embed third_party/xterm-5.5.0.js
	xtermJS []byte
	//go:embed third_party/xterm-5.5.0.css
	xtermCSS []byte
	//go:embed third_party/mermaid-12.0.0.min.js.gz
	mermaidJS []byte
	//go:embed third_party/ui-sdk-0.1.0-beta.24.js.gz
	uiSDKJS []byte
	//go:embed third_party/ui-sdk-0.1.0-beta.24.css
	uiSDKCSS []byte
)

// Handler serves /app and /dashboard (page shells), their scripts, the terminal and diagram libraries,
// /api/page?id=…, /api/screen?id=…, /api/files?id=…&path=…,
// /external/bookmarks (owner-authenticated Bookmarks page),
// /external/answer?id=… (owner-authenticated Whole answer page),
// /external/file?id=…&path=… (owner-authenticated HTML, video, or PDF),
// /api/changes?id=…&base=…[&path=…][&new=1], /api/bookmarks?id=…&topic=…&before=…,
// GET and POST /api/bookmark?id=…&bookmark=…, local browser bootstrap at
// /api/local/open and /api/local/redeem, and the control panel's /api/control?id=…,
// /api/control/peek?id=…&pane=…|thread=…&conv=…, /api/control/folders?id=…&path=…[&hidden=1],
// POST /api/control/do?id=…,
// /api/templates?id=…, /api/templates/send?id=…, and
// POST /api/annotate/bookmark?id=…, /dashboard, and the authenticated
// /api/dashboard/summary endpoint.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /app", func(w http.ResponseWriter, r *http.Request) {
		s.headers(w, "text/html; charset=utf-8")
		external := r.URL.Query().Get("from") == "external-bookmarks" || r.URL.Query().Get("from") == "external-answer"
		shell := appHTML
		if r.URL.Query().Get("from") == "external-annotate" {
			s.externalAnnotate(w, r)
			return
		}
		if external {
			w.Header().Set("X-Frame-Options", "DENY")
			policy := strings.Replace(w.Header().Get("Content-Security-Policy"), " https://telegram.org", "", 1)
			w.Header().Set("Content-Security-Policy", policy+"; frame-ancestors 'none'")
			shell = bytes.Replace(appHTML, []byte(telegramWebAppScript), nil, 1)
		} else if r.URL.Query().Get("local") == "1" {
			if !s.localShellRequest(r) {
				http.Error(w, "Open the local Board with rex-tg open.", http.StatusForbidden)
				return
			}
			w.Header().Set("X-Frame-Options", "DENY")
			policy := strings.Replace(w.Header().Get("Content-Security-Policy"), " https://telegram.org", "", 1)
			w.Header().Set("Content-Security-Policy", policy+"; frame-ancestors 'none'")
			shell = bytes.Replace(appHTML, []byte(telegramWebAppScript), nil, 1)
		}
		_, _ = w.Write(shell)
	})
	mux.HandleFunc("GET /app.js", func(w http.ResponseWriter, r *http.Request) {
		s.headers(w, "text/javascript; charset=utf-8")
		_, _ = w.Write(appJS)
	})
	mux.HandleFunc("GET /dashboard", s.dashboardShell)
	mux.HandleFunc("GET /dashboard.js", func(w http.ResponseWriter, r *http.Request) {
		s.headers(w, "text/javascript; charset=utf-8")
		_, _ = w.Write(dashboardJS)
	})
	mux.HandleFunc("GET /dashboard-auth.js", func(w http.ResponseWriter, r *http.Request) {
		s.headers(w, "text/javascript; charset=utf-8")
		_, _ = w.Write(dashboardAuthJS)
	})
	mux.HandleFunc("GET /ui-sdk-0.1.0-beta.24.js", func(w http.ResponseWriter, r *http.Request) {
		s.headers(w, "text/javascript; charset=utf-8")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Cache-Control", "public, max-age=604800, immutable")
		_, _ = w.Write(uiSDKJS)
	})
	mux.HandleFunc("GET /ui-sdk-0.1.0-beta.24.css", func(w http.ResponseWriter, r *http.Request) {
		s.headers(w, "text/css; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=604800, immutable")
		_, _ = w.Write(uiSDKCSS)
	})
	// The terminal library: versioned names, so they can be kept long.
	mux.HandleFunc("GET /xterm-5.5.0.js", func(w http.ResponseWriter, r *http.Request) {
		s.headers(w, "text/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=604800, immutable")
		_, _ = w.Write(xtermJS)
	})
	mux.HandleFunc("GET /xterm-5.5.0.css", func(w http.ResponseWriter, r *http.Request) {
		s.headers(w, "text/css; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=604800, immutable")
		_, _ = w.Write(xtermCSS)
	})
	mux.HandleFunc("GET /mermaid-12.0.0.min.js", func(w http.ResponseWriter, r *http.Request) {
		s.headers(w, "text/javascript; charset=utf-8")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Cache-Control", "public, max-age=604800, immutable")
		_, _ = w.Write(mermaidJS)
	})
	mux.HandleFunc("POST /api/local/open", s.localOpen)
	mux.HandleFunc("POST /api/local/dashboard/open", s.dashboardLocalOpen)
	mux.HandleFunc("POST /api/local/redeem", s.localRedeem)
	mux.HandleFunc("GET /api/dashboard/summary", s.dashboardSummary)
	mux.HandleFunc("GET /api/page", s.page)
	mux.HandleFunc("GET /api/screen", s.liveScreen)
	mux.HandleFunc("GET /api/files", s.fileView)
	mux.HandleFunc("GET /external/bookmarks", s.externalBookmarks)
	mux.HandleFunc("GET /external/answer", s.externalAnswer)
	mux.HandleFunc("GET /external/file", s.externalFile)
	mux.HandleFunc("GET /api/changes", s.changesView)
	mux.HandleFunc("GET /api/control", s.controlState)
	mux.HandleFunc("GET /api/control/peek", s.controlPeek)
	mux.HandleFunc("GET /api/control/folders", s.controlFolders)
	mux.HandleFunc("POST /api/control/do", s.controlDo)
	mux.HandleFunc("GET /api/config", s.configState)
	mux.HandleFunc("POST /api/config/do", s.configDo)
	mux.HandleFunc("GET /api/launch", s.launchPage)
	mux.HandleFunc("GET /api/annotate", s.annotateList)
	mux.HandleFunc("POST /api/annotate/bookmark", s.annotateBookmark)
	mux.HandleFunc("POST /api/annotate/draft", s.annotateDraft)
	mux.HandleFunc("POST /api/annotate/send", s.annotateSend)
	mux.HandleFunc("GET /api/bookmarks", s.bookmarksList)
	mux.HandleFunc("GET /api/bookmark", s.bookmarkDetail)
	mux.HandleFunc("POST /api/bookmark", s.bookmarkDelete)
	mux.HandleFunc("GET /api/templates", s.templateList)
	mux.HandleFunc("POST /api/templates", s.templateAction)
	mux.HandleFunc("POST /api/templates/send", s.templateSend)
	if !s.tailnet {
		return mux
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.localShellRequest(r) || (isLocalBootstrapPath(r.URL.Path) && localRequest(r)) || s.localSessionOK(r) {
			mux.ServeHTTP(w, r)
			return
		}
		if !fromTailnet(r) {
			s.noteRefusal("not from the tailnet")
			if strings.HasPrefix(r.URL.Path, "/api/") {
				s.headers(w, "application/json")
				http.Error(w, `{"error":"The Mini App opens only inside your tailnet. Turn on Tailscale on this device."}`, http.StatusForbidden)
				return
			}
			// The page itself: Telegram shows this instead of raw JSON.
			s.headers(w, "text/html; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write(notInTailnetHTML)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// notInTailnetHTML is the page for a device outside the tailnet.
var notInTailnetHTML = []byte(`<!doctype html><html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1"><title>rex-tg</title>
<style>body{font:17px/1.45 -apple-system,system-ui,sans-serif;margin:0;padding:28px 20px;color:#1c1c1e;background:#fff}
@media (prefers-color-scheme:dark){body{color:#f2f2f7;background:#1c1c1e}}h1{font-size:22px;margin:0 0 12px}</style></head>
<body><h1>Turn on Tailscale</h1><p>rex-tg's pages open only inside your tailnet. Turn on Tailscale on this device, then open the page again.</p></body></html>
`)

func (s *Server) headers(w http.ResponseWriter, ctype string) {
	h := w.Header()
	h.Set("Content-Type", ctype)
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self' https://telegram.org; style-src 'self' 'unsafe-inline'; connect-src 'self'; img-src 'self' data:; media-src 'self'; base-uri 'none'; form-action 'none'")
}

// allowed checks that a request is the owner's: signed by Telegram, or
// carrying the keyboard's key. The key reads pages and submits validated
// control-panel actions. Page-bound agent messages require a stronger check
// in keyCanSendBoundMessage. It answers a refused request itself.
func (s *Server) allowed(w http.ResponseWriter, r *http.Request) bool {
	s.headers(w, "application/json")
	if hasExternalMode(r) {
		if s.externalRequestOK(r) {
			return true
		}
		s.noteRefusal("external page request from an unverified Tailscale login")
		http.Error(w, `{"error":"External pages open only on your own Tailscale account."}`, http.StatusForbidden)
		return false
	}
	if s.localSessionOK(r) {
		return true
	}
	if r.Header.Get("X-Telegram-Init-Data") == "" && r.Header.Get("X-Rex-Key") != "" {
		if !s.keyed(r) {
			s.noteRefusal("wrong key")
			http.Error(w, `{"error":"This button is old. Send /help in the chat for new buttons."}`, http.StatusForbidden)
			return false
		}
		if s.tailnet && s.logins != nil && !s.logins.KeyLoginOK(r.Header.Get("X-Rex-Key"), tailnetLogin(r)) {
			s.noteRefusal("the key from another Tailscale login")
			http.Error(w, `{"error":"These buttons open only on your own Tailscale account. Open them on your phone, or send /rekey in the chat to start over."}`, http.StatusForbidden)
			return false
		}
		return true
	}
	user, err := CheckInitData(r.Header.Get("X-Telegram-Init-Data"), s.secret, s.now(), MaxAge)
	owner := s.owner()
	if err != nil || owner == 0 || user != owner {
		s.noteRefusal(refusal(err, owner))
		http.Error(w, `{"error":"Open this page from its button in Telegram."}`, http.StatusForbidden)
		return false
	}
	if s.tailnet && s.logins != nil {
		s.logins.Owner(tailnetLogin(r)) // Telegram vouches that this is the owner
	}
	return true
}

// keyed tells whether r carries the keyboard's key and no init data: a page
// that a keyboard button opened.
func (s *Server) keyed(r *http.Request) bool {
	k := r.Header.Get("X-Rex-Key")
	return k != "" && r.Header.Get("X-Telegram-Init-Data") == "" && s.keyOK != nil && s.owner() != 0 && s.keyOK(k)
}

// keyCanSendBoundMessage permits a keyboard page to send only when it came
// through Tailscale and that login is trusted for the current key.
func (s *Server) keyCanSendBoundMessage(r *http.Request) bool {
	return s.tailnet && s.logins != nil && s.keyed(r) && fromTailnet(r) &&
		s.logins.KeyLoginOK(r.Header.Get("X-Rex-Key"), tailnetLogin(r))
}

func (s *Server) canSendBoundMessage(r *http.Request) bool {
	if r.Header.Get(externalBookmarksHeader) == "1" {
		return s.externalBookmarksRequestOK(r)
	}
	if s.localSessionOK(r) {
		return true
	}
	if s.keyed(r) {
		return s.keyCanSendBoundMessage(r)
	}
	_, err := CheckInitData(r.Header.Get("X-Telegram-Init-Data"), s.secret, s.now(), ActMaxAge)
	return err == nil
}

// noteRefusal counts a refused request; the address may be reachable by
// others, so refusals are logged at most once a minute.
func (s *Server) noteRefusal(reason string) {
	s.refused.Add(1)
	if now := s.now().UnixNano(); s.log != nil && now-s.refusedAt.Load() >= int64(time.Minute) {
		s.refusedAt.Store(now)
		s.log.Info("mini app: refused requests", "count", s.refused.Swap(0), "last_reason", reason)
	}
}

// loadKind loads the page of the request's id. With kind set, the page must
// be of that kind. It answers a missing page itself.
func (s *Server) loadKind(w http.ResponseWriter, r *http.Request, kinds ...string) (Page, bool) {
	p, ok := s.load(r.URL.Query().Get("id"))
	kindOK := len(kinds) == 0
	for _, kind := range kinds {
		kindOK = kindOK || kind == "" || p.Kind == kind
	}
	if !ok || !kindOK {
		http.Error(w, `{"error":"This page is gone."}`, http.StatusNotFound)
		return Page{}, false
	}
	return p, true
}

func (s *Server) page(w http.ResponseWriter, r *http.Request) {
	if !s.allowed(w, r) {
		return
	}
	p, ok := s.loadKind(w, r)
	if !ok {
		return
	}
	var body string
	switch p.Kind {
	case KindDiff:
		body = RenderDiff(p.Text)
	case KindScreen, KindFiles, KindChanges, KindProject, KindControl, KindConfig, KindAnnotate, KindTemplates, KindBookmarks: // the page asks for its content itself
	default:
		body = RenderAnswer(p.Text)
	}
	at := ""
	if !p.At.IsZero() {
		at = p.At.Local().Format("Jan 2 15:04")
	}
	out := map[string]any{"kind": p.Kind, "title": p.Title, "html": body, "at": at, "thread": p.Thread, "conv": p.Conv}
	if p.Kind == KindFiles && p.InitialFile != "" {
		out["initial_file"] = p.InitialFile
	}
	if s.annot != nil && (p.Kind == KindAnswer || p.Kind == KindAnnotate) {
		out["bot"] = s.annot.BotName() // for t.me links (Annotate's "Put in message box")
	}
	out["can_open_external_html"] = s.externalFileAvailable(p)
	out["can_open_external_video"] = s.externalFileAvailable(p)
	out["can_open_external_pdf"] = s.externalFileAvailable(p)
	out["can_open_external_bookmarks"] = p.Kind == KindBookmarks && s.externalBookmarksAvailable(tailnetLogin(r))
	out["can_open_external_answer"] = p.Kind == KindAnswer && s.externalAnswerAvailable(tailnetLogin(r))
	out["can_open_external_annotate"] = p.Kind == KindAnnotate && s.externalAnnotateAvailable(tailnetLogin(r))

	if s.annot != nil && s.control != nil && (p.Kind == KindAnnotate || p.Kind == KindAnswer) && p.Thread > 0 && p.Conv > 0 {
		out["can_send_notes"] = s.canSendBoundMessage(r)
	}
	if p.Kind == KindTemplates {
		if s.templates != nil {
			out["can_manage_templates"] = s.canSendBoundMessage(r)
		}
		if s.control != nil && p.Thread > 0 && p.Conv > 0 {
			out["can_send_templates"] = s.canSendBoundMessage(r)
		}
	}
	_ = json.NewEncoder(w).Encode(out)
}

// liveScreen answers a refresh of a live screen.
func (s *Server) liveScreen(w http.ResponseWriter, r *http.Request) {
	if !s.allowed(w, r) {
		return
	}
	p, ok := s.loadKind(w, r, KindScreen)
	if !ok {
		return
	}
	sc := Screen{Error: "The live screen is off."}
	if s.screen != nil {
		sc = s.screen(p)
	}
	_ = json.NewEncoder(w).Encode(sc)
}

// filesKey is the key of a file browser read in Server.reads.
func filesKey(dir, rel string, allowIgnored bool) string {
	key := "files\x00" + dir + "\x00" + rel
	if allowIgnored {
		key += "\x00offered"
	}
	return key
}

func offeredFileForPage(p Page, rel string) string {
	if p.Kind == KindFiles && p.InitialFile != "" && cleanFilePath(rel) == cleanFilePath(p.InitialFile) {
		return p.InitialFile
	}
	return ""
}

// fileView answers a folder or file of a files page, or a file link from a
// page-bound answer or Annotate page. The read may wait for macOS (slowread.go).
func (s *Server) fileView(w http.ResponseWriter, r *http.Request) {
	if !s.allowed(w, r) {
		return
	}
	p, ok := s.loadKind(w, r, KindFiles, KindProject, KindAnswer, KindAnnotate)
	if !ok {
		return
	}
	if p.Dir == "" || s.files == nil || !s.files() {
		http.Error(w, `{"error":"The file browser is off."}`, http.StatusNotFound)
		return
	}
	rel := r.URL.Query().Get("path")
	linkedPage := p.Kind == KindAnswer || p.Kind == KindAnnotate
	if linkedPage && strings.TrimSpace(rel) == "" {
		http.Error(w, `{"error":"This file link is not valid."}`, http.StatusNotFound)
		return
	}
	v, err := s.readFile(r, p.Dir, rel, offeredFileForPage(p, rel))
	if errors.Is(err, errSlowRead) {
		http.Error(w, slowReadText("this file or folder"), http.StatusServiceUnavailable)
		return
	}
	if errors.Is(err, errReadLimit) {
		http.Error(w, readLimitText("file or folder"), http.StatusServiceUnavailable)
		return
	}
	if err != nil || (linkedPage && v.Dir) {
		http.Error(w, `{"error":"This file is not there, or it is hidden."}`, http.StatusNotFound)
		return
	}
	_ = json.NewEncoder(w).Encode(v)
}

// readFile uses the same bounded, deduplicated Browse read for the Mini App
// JSON view and the owner-authenticated external HTML preview.
func (s *Server) readFile(r *http.Request, root, rel, offeredFile string) (View, error) {
	ctx := context.WithoutCancel(r.Context())
	allowIgnored := offeredFile != "" && cleanFilePath(rel) == cleanFilePath(offeredFile)
	got, err := s.reads.do(filesKey(root, rel, allowIgnored), s.wait, func() (any, error) {
		return browse(ctx, root, rel, s.redact, offeredFile)
	})
	if err != nil {
		return View{}, err
	}
	v, ok := got.(View)
	if !ok {
		return View{}, ErrNoFile
	}
	return v, nil
}

func hasExternalMode(r *http.Request) bool {
	return r.Header.Get(externalBookmarksHeader) != "" || r.Header.Get(externalAnswerHeader) != "" || r.Header.Get(externalAnnotateHeader) != ""
}

func (s *Server) externalRequestOK(r *http.Request) bool {
	if r.Header.Get("X-Telegram-Init-Data") != "" || r.Header.Get("X-Rex-Key") != "" {
		return false
	}
	bookmarks, answer := r.Header.Get(externalBookmarksHeader), r.Header.Get(externalAnswerHeader)
	annotate := r.Header.Get(externalAnnotateHeader)
	if annotate != "" {
		return annotate == "1" && bookmarks == "" && answer == "" && s.externalAnnotateRequestOK(r)
	}
	if bookmarks == "1" && answer == "" {
		return s.externalBookmarksRequestOK(r)
	}
	if answer == "1" && bookmarks == "" {
		return s.externalAnswerRequestOK(r)
	}
	return false
}

// External pages also require a paired owner, like every other path: a
// learned or configured Tailscale login alone must not keep reading after
// `rex-tg unpair`, including before the daemon restarts (s.owner reads the
// owner fresh, so the gate closes the moment the revocation commits).
func (s *Server) externalBookmarksAvailable(login string) bool {
	return s.tailnet && s.owner() != 0 && s.bookmarks != nil && s.launch != nil && s.logins != nil && s.logins.OwnerLoginOK(login)
}

func (s *Server) externalAnswerAvailable(login string) bool {
	return s.tailnet && s.owner() != 0 && s.logins != nil && s.logins.OwnerLoginOK(login)
}

func (s *Server) externalBookmarksRequestOK(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet:
		if r.URL.Path != "/api/page" && r.URL.Path != "/api/bookmarks" && r.URL.Path != "/api/bookmark" {
			return false
		}
	case http.MethodPost:
		if r.URL.Path != "/api/bookmark" {
			return false
		}
	default:
		return false
	}
	if !fromTailnet(r) || !s.externalBookmarksAvailable(tailnetLogin(r)) {
		return false
	}
	p, ok := s.load(r.URL.Query().Get("id"))
	return ok && p.Kind == KindBookmarks
}

// externalBookmarks opens a fresh global Bookmarks page for an authenticated
// owner device. Its URL carries neither the keyboard key nor Telegram init data.
func (s *Server) externalBookmarks(w http.ResponseWriter, r *http.Request) {
	if !fromTailnet(r) || !s.externalBookmarksAvailable(tailnetLogin(r)) {
		s.noteRefusal("external bookmarks from an unverified Tailscale login")
		http.NotFound(w, r)
		return
	}
	launched := s.launch.Launch(r.Context(), ViewBookmarks, 0)
	if launched.Page == "" {
		s.headers(w, "text/plain; charset=utf-8")
		http.Error(w, "Bookmarks are unavailable right now.", http.StatusServiceUnavailable)
		return
	}
	s.headers(w, "text/html; charset=utf-8")
	location := "/app?p=" + url.QueryEscape(launched.Page) + "&from=external-bookmarks"
	http.Redirect(w, r, location, http.StatusSeeOther)
}

func (s *Server) externalAnswerRequestOK(r *http.Request) bool {
	if r.Method != http.MethodGet || r.URL.Path != "/api/page" ||
		!fromTailnet(r) || !s.externalAnswerAvailable(tailnetLogin(r)) {
		return false
	}
	p, ok := s.load(r.URL.Query().Get("id"))
	return ok && p.Kind == KindAnswer
}

// externalAnswer opens an existing Whole answer page for the verified owner.
// The page ID is not a credential; every API read rechecks the Tailscale login.
func (s *Server) externalAnswer(w http.ResponseWriter, r *http.Request) {
	login := tailnetLogin(r)
	if !fromTailnet(r) || !s.externalAnswerAvailable(login) {
		s.noteRefusal("external answer from an unverified Tailscale login")
		http.NotFound(w, r)
		return
	}
	pageID := r.URL.Query().Get("id")
	p, ok := s.load(pageID)
	if !ok || p.Kind != KindAnswer {
		http.NotFound(w, r)
		return
	}
	s.headers(w, "text/html; charset=utf-8")
	location := "/app?p=" + url.QueryEscape(pageID) + "&from=external-answer"
	http.Redirect(w, r, location, http.StatusSeeOther)
}

func (s *Server) externalFileAvailable(p Page) bool {
	if !s.tailnet || s.owner() == 0 || s.logins == nil || s.files == nil || !s.files() || p.Dir == "" {
		return false
	}
	return p.Kind == KindFiles || p.Kind == KindProject || p.Kind == KindAnswer || p.Kind == KindAnnotate
}

// externalFile opens one HTML, video, or PDF file for an authenticated owner
// device. It deliberately does not accept the Mini App key or Telegram init
// data in the URL; Tailscale Serve supplies the login identity.
func (s *Server) externalFile(w http.ResponseWriter, r *http.Request) {
	login := tailnetLogin(r)
	if !s.tailnet || !fromTailnet(r) || s.owner() == 0 || s.logins == nil || !s.logins.OwnerLoginOK(login) {
		s.noteRefusal("external file preview from an unverified Tailscale login")
		http.NotFound(w, r)
		return
	}
	p, ok := s.load(r.URL.Query().Get("id"))
	if !ok || !s.externalFileAvailable(p) {
		http.NotFound(w, r)
		return
	}
	rel := r.URL.Query().Get("path")
	ext := strings.ToLower(path.Ext(rel))
	if strings.TrimSpace(rel) == "" {
		http.NotFound(w, r)
		return
	}
	if ext == ".html" || ext == ".htm" {
		externalHTMLHeaders(w)
		s.externalHTMLFile(w, r, p, rel)
		return
	}
	if ext == ".pdf" {
		s.externalPDFFile(w, r, p, rel)
		return
	}
	if _, ok := videoTypes[ext]; !ok {
		http.NotFound(w, r)
		return
	}
	f, info, err := openExternalVideo(r.Context(), p.Dir, rel, offeredFileForPage(p, rel))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	h := w.Header()
	h.Set("Content-Type", videoTypes[ext])
	h.Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": filepath.Base(rel)}))
	h.Set("Accept-Ranges", "bytes")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "default-src 'none'; media-src 'self'; frame-ancestors 'none'; sandbox")
	http.ServeContent(w, r, filepath.Base(rel), info.ModTime(), f)
}

func (s *Server) externalPDFFile(w http.ResponseWriter, r *http.Request, p Page, rel string) {
	f, info, err := openExternalPDF(r.Context(), p.Dir, rel, offeredFileForPage(p, rel))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	h := w.Header()
	h.Set("Content-Type", "application/pdf")
	h.Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": filepath.Base(rel)}))
	h.Set("Accept-Ranges", "bytes")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; sandbox")
	http.ServeContent(w, r, filepath.Base(rel), info.ModTime(), f)
}

func (s *Server) externalHTMLFile(w http.ResponseWriter, r *http.Request, p Page, rel string) {
	ext := strings.ToLower(path.Ext(rel))
	if ext != ".html" && ext != ".htm" {
		http.NotFound(w, r)
		return
	}
	v, err := s.readFile(r, p.Dir, rel, offeredFileForPage(p, rel))
	if errors.Is(err, errSlowRead) || errors.Is(err, errReadLimit) {
		http.Error(w, "The file could not be loaded right now. Return to the Mini App and try again.", http.StatusServiceUnavailable)
		return
	}
	if err != nil || v.Dir || !strings.HasPrefix(v.HTML, `<iframe class="html-viewer"`) {
		http.NotFound(w, r)
		return
	}
	_, _ = w.Write([]byte(v.externalHTML))
}

func externalHTMLHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	// The sandbox directive applies to the top-level document too. This keeps
	// the raw source useful as a rendered page without granting scripts,
	// network access, forms, frames, or top-level navigation.
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'none'; connect-src 'none'; img-src data:; style-src 'unsafe-inline'; font-src data:; object-src 'none'; frame-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'; navigate-to 'none'; sandbox")
}

// changesView answers the list of a changes page (base: BaseHead,
// BaseBranch, or "" to choose), or with path the change of one file (new=1:
// the new file that git does not track).
func (s *Server) changesView(w http.ResponseWriter, r *http.Request) {
	if !s.allowed(w, r) {
		return
	}
	p, ok := s.loadKind(w, r, KindChanges, KindProject)
	if !ok {
		return
	}
	if s.changes == nil || !s.changes() {
		http.Error(w, `{"error":"The changes view is off."}`, http.StatusNotFound)
		return
	}
	q := r.URL.Query()
	base := q.Get("base")
	var turn TurnRange
	if s.turn != nil {
		turn = s.turn(p)
	}
	if base != "" && base != BaseHead && base != BaseBranch && base != BaseTurn {
		http.Error(w, `{"error":"No such base."}`, http.StatusBadRequest)
		return
	}
	if rel := q.Get("path"); rel != "" {
		if base == "" {
			base = BaseHead
		}
		fc, err := ChangeOf(r.Context(), p.Dir, rel, base, q.Get("new") == "1", turn, s.redact)
		if err != nil {
			http.Error(w, `{"error":"This file has no changes now, or it is hidden."}`, http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(fc)
		return
	}
	l, err := ListChanges(r.Context(), p.Dir, base, turn)
	switch {
	case errors.Is(err, ErrNotRepo):
		http.Error(w, `{"error":"This folder is not in a git repository now."}`, http.StatusNotFound)
		return
	case errors.Is(err, ErrNoBase) && base == BaseTurn:
		http.Error(w, `{"error":"No turn of the agent in this repository was kept yet."}`, http.StatusNotFound)
		return
	case errors.Is(err, ErrNoBase):
		http.Error(w, `{"error":"This repository has no main branch to compare with."}`, http.StatusNotFound)
		return
	case err != nil:
		http.Error(w, `{"error":"Could not read the changes: git failed or took too long."}`, http.StatusInternalServerError)
		return
	}
	l.At = s.now().Format("15:04:05")
	_ = json.NewEncoder(w).Encode(l)
}

func refusal(err error, owner int64) string {
	switch {
	case err != nil:
		return err.Error()
	case owner == 0:
		return "not paired"
	}
	return "not the owner"
}

// md renders Markdown with GitHub's tables and strikethrough. Raw HTML in the
// text is left out and dangerous links are dropped (goldmark's defaults).
var md = goldmark.New(goldmark.WithExtensions(extension.GFM))

// RenderAnswer renders an answer's Markdown to HTML.
func RenderAnswer(text string) string {
	var b bytes.Buffer
	if err := md.Convert([]byte(text), &b); err != nil {
		return "<pre>" + html.EscapeString(text) + "</pre>"
	}
	return b.String()
}

// RenderDiff renders a unified diff: a block per file, added and removed
// lines marked.
func RenderDiff(diff string) string {
	var b strings.Builder
	open := false
	for _, l := range strings.Split(strings.TrimRight(diff, "\n"), "\n") {
		if strings.HasPrefix(l, "diff --git ") {
			if open {
				b.WriteString("</div>")
			}
			name := strings.TrimPrefix(l, "diff --git ")
			if i := strings.Index(name, " b/"); i >= 0 {
				name = name[i+3:]
			}
			b.WriteString(`<div class="file"><div class="name">` + html.EscapeString(name) + `</div>`)
			open = true
			continue
		}
		class := "ctx"
		switch {
		case strings.HasPrefix(l, "+++"), strings.HasPrefix(l, "---"), strings.HasPrefix(l, "index "),
			strings.HasPrefix(l, "new file"), strings.HasPrefix(l, "deleted file"), strings.HasPrefix(l, "similarity"),
			strings.HasPrefix(l, "rename "), strings.HasPrefix(l, "old mode"), strings.HasPrefix(l, "new mode"):
			class = "meta"
		case strings.HasPrefix(l, "@@"):
			class = "hunk"
		case strings.HasPrefix(l, "+"):
			class = "add"
		case strings.HasPrefix(l, "-"):
			class = "del"
		}
		b.WriteString(`<div class="` + class + `">` + html.EscapeString(l) + "</div>")
	}
	if open {
		b.WriteString("</div>")
	}
	return `<div class="diff">` + b.String() + "</div>"
}
