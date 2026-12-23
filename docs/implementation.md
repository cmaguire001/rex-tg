# rex-tg implementation guide

This guide is the contract between the packages of rex-tg. [design.md](design.md) says what the system does; this file says how the code is split and what each package exports. Keep the two in sync. Start with the [architecture, feature, and command guide](architecture.md) for diagrams and the user catalog, and the [contribution guide](../CONTRIBUTING.md) for development setup and test rules.

## Toolchain and rules

- Go 1.27.3 or newer; `.tool-versions` pins 1.27.3 (mise). Module path: `rex-tg`. Run Go commands from the repository root. If `go version` is older, run `eval "$(mise env -s bash)"` first.
- `make check` runs gofmt, `go vet`, staticcheck v0.8.2, and `go test -race ./...`.
- **Do not change `go.mod` or `go.sum`.** Do not run `go get` or `go mod tidy`. The direct third-party modules are already pinned in `go.mod`: `github.com/BurntSushi/toml`, `github.com/fsnotify/fsnotify`, `github.com/tidwall/gjson`, `github.com/tidwall/sjson`, `github.com/yuin/goldmark`, `golang.org/x/image`, `gopkg.in/natefinch/lumberjack.v2`, and `modernc.org/sqlite`. They also bring transitive dependencies; inspect `go list -m all` and [third-party notices](../THIRD_PARTY_NOTICES.md) rather than treating the direct-import list as the full distribution inventory.
- **Do not change `internal/agents/agents.go`.** It is the shared event contract. If a change is needed, report it instead.
- Each package has a package doc comment. Exported identifiers have doc comments.
- No panics on bad input. Errors carry context (`fmt.Errorf("…: %w", err)`). I/O takes a `context.Context`.
- No global mutable state. Time comes from parameters (`now time.Time`) or an injected clock, so tests are deterministic.
- Tests are table-driven where it fits, test behavior through the package's exported API (the seams in [plan.md](plan.md#tests)), and use synthetic data only. Never copy real transcripts, tokens, or user data into tests.
- Test data lives in the package's own `testdata/` folder.
- Never write to the user's real config or state: `~/.claude`, `~/.codex`, `~/.pi`, `~/Library/LaunchAgents`, `~/.local/state/rex-tg`. Tests use `t.TempDir()`.

## Package map

| Package | Purpose | Depends on |
| --- | --- | --- |
| `internal/agents` | Shared event types and the `Adapter` interface (fixed) | — |
| `internal/automation` | Validated trigger, source-observation, and bounded Pi text-run contracts | stdlib |
| `internal/agents/pi`, `claude`, `codex` | Transcript parsers, one per runtime | `agents` |
| `internal/format` | Markdown to Telegram HTML, splitting into parts, UTF-16 length, secret removal | goldmark |
| `internal/telegram` | Small Bot API client and error classes | stdlib |
| `internal/telegram/tgtest` | Fake Bot API server for tests | `telegram` |
| `internal/rex` | Wrapper around the `rex` CLI, including the event stream | stdlib |
| `internal/rex/rextest` | Fake `rex` CLI for tests | `rex` |
| `internal/store` | SQLite schema, migrations, durable automation lifecycle, pending reactions, and all queries | sqlite, `agents`, `automation` |
| `internal/tail` | Offset-based JSONL follower | fsnotify |
| `internal/turn` | Turn tracker and progress message renderer (pure) | `agents` |
| `internal/install` | Hook, skill, extension, and launchd installers | gjson, sjson, `extensions` |
| `extensions` | Embedded pi extension and portable `rex-tg` skill sources | — |
| `internal/config` | TOML config with defaults | toml |
| `internal/registry` | Panes, sessions, state merge, take-over and resume rules (pure) | `agents` |
| `internal/inbound` | Safety checks, waiting queue policy, echo matching | `agents` |
| `internal/sender` | The only writer to Telegram: outbox, parts, rate limits, progress messages | `format`, `store`, `telegram` |
| `internal/keychain` | The bot token in the macOS Keychain, through `security` | stdlib |
| `internal/miniapp` | Mini App server: Telegram signature, keyboard key, Tailscale-owner, and loopback session checks; local Board tickets/sessions; page rendering, live screen, read-only file browser, changes view, control panel (`Control`, `ControlAction.Check`, `ListFolders`, session Board, and owner-reviewed Automations), keyboard pages (`Launcher`, optional `ExactAnnotateLauncher`, `/api/launch`), Annotate (including page-bound answer bookmarking), shared Templates (`TemplateRepository`, `/api/templates`, `/api/templates/send`, shared ordering), and owner-scoped Bookmarks (`/api/bookmarks`, `/api/bookmark`) | goldmark |
| `internal/termimg` | The `/screen` picture (PNG), from terminal lines | `golang.org/x/image` |
| `internal/daemon` | Wiring: core loop, sender, router, alerts, durable automation scheduler/runner, and housekeeping | everything |
| `cmd/rex-tg` | CLI: `daemon`, `hook`, `login`, `new`, `install`, `uninstall`, `open`, `status`, `doctor` | everything |

## internal/agents/{pi,claude,codex}

Each package exports `func New() agents.Adapter`. Formats are in [agent-transcripts.md](agent-transcripts.md).

- Keys: `agents.Key(runtime, sessionID, lineID)` with the line's own ID (pi entry `id`, Claude `uuid`, Codex `payload.id`), or `agents.FallbackKey` when the line has none. A line that yields several events gives each a distinct key by appending `#<n>` (for example one Claude line never has two blocks, but a pi assistant message can hold text plus several tool calls).
- Event order within a line follows the content blocks.
- `Tool.Label` rules (design D14): Claude Bash uses `input.description` when set, else `input.command`; file tools use the path (relative to the session's cwd when it is inside it); search tools use the pattern; web tools use the URL or query; subagents use the description. Labels are single-line and at most `agents.MaxLabel` runes. Labels are not redacted here.
- `Tool.Kind` maps tool names to kinds (read, edit, shell, search, web, subagent, plan, other).
- Final vs commentary: pi `stopReason` `stop` = Final, `toolUse` = Commentary, `error` = Error; Claude `message.stop_reason` `end_turn` = Final, anything else = Commentary, and lines with `isApiErrorMessage` = Error; Codex `payload.phase` `final_answer` = Final, `commentary` = Commentary.
- Prompts: pi `role=user` text; Claude `type=user` with string content or text blocks, skipping `isMeta`, tool results, and command wrappers (`<command-name>`, `<local-command-stdout>`, `<command-message>`, `<system-reminder>`-only content); Codex `event_msg` `item_completed` with `item.type=UserMessage`.
- Codex reads replies only from `response_item` (`message`, `role=assistant`) and emits `TurnEnd` for `event_msg` `task_complete`; it ignores `item_completed` `AgentMessage`.
- `Input()` values (confirmed by spike S2 for all three): `{PasteEnterDelay: 300ms, SubmitKey: "enter", InterruptKeys: ["escape"], WhileWorking: "steer"}`.

### Controller (optional, in `internal/agents`)

An adapter may also implement `agents.Controller`. The daemon finds it with a type assertion, so adapters that do not support controls need no change.

```go
type Control struct{ Name, Title string; Choices []string; Free bool } // Name is the Telegram command: "model", "effort"
type Controller interface {
    Controls() []Control
    Command(control, value string, cur map[string]string) (string, error) // the text to type
    Seen(line []byte) map[string]string                                   // values shown by one transcript line
}
type ChoiceSource interface{ Choices(home, control string) []string }     // optional: choices from the agent's files
func FindControl(cs []Control, name string) (Control, bool)
func (c Control) CheckValue(value string) (string, error) // trims; a choice matches ignoring case; a free value must match [A-Za-z0-9][A-Za-z0-9._:/\[\]-]{0,79}
func CheckControl(cs []Control, control, value string) (string, error) // adapters call it first in Command
func ValidValue(v string) bool
func MergeSeen(cur, add map[string]string) bool
```

- `Seen` is separate from `ParseLine`, so events do not change. It returns values by control name and must not panic. It does a cheap byte check first, because it runs for every line.
- `cur` holds the latest values seen. It may lack a key. Codex needs both keys: `Command("effort", …)` without `cur["model"]` returns "send a message first, so rex-tg sees the model".
- Claude: `/model <v>`, `/effort <v>`. Seen: assistant lines, `message.model` and the top-level `effort` string. The Config page uses managed and linked profile `modelPicker` settings plus the `availableModels` allowlist; without a custom list it keeps the adapter's built-in choices. Codex: `/model <model> --reasoning=<level>`. Seen: `turn_context` `payload.model` and `payload.effort`. The Config page reads `visibility: "list"` models from the linked session profile's configured catalog or `models_cache.json`. pi: `/model <v>`, `/thinking <level>` (the control is still called `effort`). Seen: `model_change` (`provider/modelId`), `thinking_level_change`, and assistant messages (`provider`, `model`, `thinkingLevel`). The Config page reads the linked session's scoped models from rex-tg's Pi extension.
- The daemon side is `daemon/controls.go`. `config.RuntimeInput.Choices` (`[agents.<name>.choices]`) replaces the choices of a control.

## internal/format

```go
func Escape(s string) string                 // escapes &, <, > for Telegram HTML
func RenderHTML(markdown string) string      // Telegram HTML subset: b, i, s, u, code, pre, a, blockquote
func Plain(markdown string) string           // readable plain text, for the parse-error fallback
func UTF16Len(s string) int
func VisibleLen(html string) int             // UTF-16 length after Telegram parses the HTML
func Redact(s string) string                 // replaces secrets with "[redacted]"
func Truncate(s string, maxRunes int) string // one line, ends with "…" when cut
type Part struct{ HTML, Plain string }
func Parts(markdown string, limit int) []Part
```

- `RenderHTML`: headings become bold lines; lists become `• ` or `1. ` lines; fenced code becomes `<pre><code class="language-x">`; tables become a `<pre>` block; images become their alt text and URL; raw HTML in the Markdown is escaped, never passed through; links become `<a href>` only for http, https, and mailto URLs.
- `Parts`: splits at blank lines first, then at line ends, then hard; never inside a fenced code block unless the block alone is too long, in which case the block is split and each piece is fenced again; every part's `VisibleLen` is at most `limit`, including the ` (i/n)` suffix that is added when there is more than one part.
- `Redact` patterns: `sk-` and `sk-ant-` keys, `ghp_`/`gho_`/`ghu_`/`ghs_`/`ghr_`/`github_pat_` tokens, `AKIA…` AWS keys, `xox[abprs]-` Slack tokens, `-----BEGIN … PRIVATE KEY-----` blocks, JWTs (`eyJ….eyJ….…`), Telegram bot tokens (`\d{8,10}:[A-Za-z0-9_-]{35}`), and `Bearer <token>` headers.

## internal/telegram and internal/telegram/tgtest

```go
func New(token string, opts ...Option) *Client // WithBaseURL(string), WithHTTPClient(*http.Client)
func (c *Client) GetMe(ctx) (User, error)
func (c *Client) GetUpdates(ctx, offset int64, timeoutSec int, allowed []string) ([]Update, error)
func (c *Client) SendMessage(ctx, SendMessageParams) (Message, error)
func (c *Client) EditMessageText(ctx, EditMessageTextParams) (Message, error)
func (c *Client) EditMessageReplyMarkup(ctx, chatID, messageID int64, markup *InlineKeyboardMarkup) error
func (c *Client) DeleteMessage(ctx, chatID, messageID int64) error
func (c *Client) SetMessageReaction(ctx, chatID, messageID int64, emoji string) error // "" clears
func (c *Client) SendChatAction(ctx, chatID, threadID int64, action string) error
func (c *Client) CreateForumTopic(ctx, chatID int64, name string) (ForumTopic, error)
func (c *Client) EditForumTopic(ctx, chatID, threadID int64, name string) error
func (c *Client) CloseForumTopic(ctx, chatID, threadID int64) error
func (c *Client) AnswerCallbackQuery(ctx, id, text string, showAlert bool) error
func (c *Client) SetMyCommands(ctx, cmds []BotCommand) error
func (c *Client) SendDocument(ctx, chatID, threadID int64, filename string, data []byte, caption string, silent bool) (Message, error)
func (c *Client) GetFile(ctx, fileID string) (File, error)
func (c *Client) DownloadFile(ctx, filePath string, w io.Writer, maxBytes int64) error
func (c *Client) OnMessage(fn func(chatID, messageID int64)) // gets the number of each sent message and of each message in an update; nil removes it
func (c *Client) CurrentHold() (Hold, bool)                  // the Telegram wait in force, if any (see the hold bullets below)
func (c *Client) SetHold(h Hold)                             // puts back a kept hold that is still on and longer than the current one
func (c *Client) OnHold(fn func(Hold))                       // gets each new or longer hold; nil removes it
func Classify(err error) Class
```

- The reply keyboard's buttons are `inbound.Buttons` (label and command: Panel `rt`, Screen `screen`, Project `project`, Annotate `annotate`, Templates `templates`). Config is a tab inside Project. `inbound.RouteText` reads an exact label, without emoji variation selectors, as `/<command>` before it routes the text. It also recognizes the old Config label so a stale keyboard cannot send it to the agent. With the Mini App ready, the daemon sends current buttons as `web_app` buttons (`KeyboardButton.WebApp`) whose address carries the buttons' key and the topic; a tap then sends no message.
- `Message.WebAppData` (`Data`, `ButtonText`) is the service message that older Annotate pages made with `WebApp.sendData`; the daemon still reads their `{"v":1,"a":"annotate","d":"<draft id>"}` data from the owner. Current keyboard pages send through `/api/annotate/send` or `/api/templates/send` with the key and verified Tailscale login. Templates and their order are shared in the SQLite database; new templates go first, legacy localStorage copies import without overwriting shared items, and deletion tombstones prevent restoration. Reordering supplies the page's expected order and the new order; the store compares the expected order inside the transaction, so stale pages cannot overwrite a newer order. The send endpoint binds the message to its page's topic/session and uses a durable action claim plus stable queued row id for retries.
- Mini App server options: `WithLaunch(l Launcher, keyOK func(string) bool)` (the keyboard pages; `keyOK` checks `X-Rex-Key`), `WithAnnotate(a Annotations)`, `WithTailnetOnly(on bool)` (`[miniapp] tailnet_only`). The loopback Board bootstrap uses `POST /api/local/open` (a one-use ticket) and `POST /api/local/redeem` (an HttpOnly, SameSite=Strict cookie); the daemon keeps tickets/sessions in memory, checks direct loopback on every request, and requires same-origin metadata for writes. Local tickets expire in two minutes and sessions in eight hours; process restart invalidates both. `Launcher.Launch(ctx, view, thread) LaunchResult` returns `{page}`, `{pick}` or `{error}`; it sends nothing. An optional `ExactAnnotateLauncher` implements `LaunchAnnotateExact(ctx, thread, conv) (LaunchResult, error)`. `/api/launch?go=annotate&t=<thread>&conv=<conversation>` uses this exact path; malformed pairs are rejected, and a stale pair returns HTTP 409 rather than falling back to a picker or current session. The returned page stays pinned to that conversation. `Annotations` has `Answers(ctx, thread, conv, before, n)` (one session, newest first, `AnswerItem{ID, At, Markdown, Plain}`; `store.AnswersBefore(..., session)` filters by the event key prefix), `SaveDraft(ctx, thread, conv, text)` and `BotName()`. `POST /api/annotate/send` turns signed notes, or notes from a key request with a verified owner Tailscale login, into `ControlAction{Op: OpNotes, Act, Thread, Conv: <the page's>, Text}` for `Control.Do`. `WithLogins(Logins)` limits the key to the owner's Tailscale logins (`Owner(login)` from signed requests, `KeyLoginOK(login)`). `config.Config.MiniAppProblem()` keeps the Mini App off with an unsafe `listen`.
- `SendMessageParams`: `ChatID`, `MessageThreadID`, `Text`, `ParseMode` (`"HTML"` or `""`), `DisableNotification`, `ReplyMarkup *InlineKeyboardMarkup`, `Keyboard *ReplyKeyboardMarkup` (a reply keyboard, sent as `reply_markup` only when `ReplyMarkup` is nil), `ReplyToMessageID`; link previews are always off (`link_preview_options.is_disabled`). `InlineKeyboardButton.CopyText` sends Telegram's `copy_text` action, limited to 256 UTF-16 units here.
- Errors: an `*APIError{Method, Code, Description, RetryAfter, Held, Local}` when Telegram answers `ok: false`, or when the client refuses a call during a hold (then `Local` is set, and no request is made). Network errors, timeouts, and 5xx answers come back as `*UnknownOutcomeError`, because the request may have taken effect.
- A 429 whose `retry_after` is at least `HoldAfter` (5 min) holds the chat, unless its method is one of the unheld ones (`getUpdates`, `getMe`, `getFile`, `setMyCommands`, `getMyCommands`, `deleteMyCommands`, `deleteWebhook`, `getWebhookInfo`). The client logs it (`Telegram rate limit`), sets `APIError.Held`, and refuses every other call until the wait ends (`held`, checked first in `call`, so no request is made). `CurrentHold()` returns the hold in force, as `Hold{Method, Since, Until}`. `SetHold` puts back a kept hold, and `OnHold` gets each new or longer hold (the daemon keeps it in KV `telegram_hold`). `WithClock` sets the clock for tests.
- `WithSource` labels shared Bot API methods with a fixed operation name. Other calls use `direct`. With logging enabled, `FlushRequestCounts` reports nonempty counts of HTTP attempts by source and method. The daemon flushes every five minutes and on shutdown. A remote 429 logs its source and flushes the counts immediately. The counters contain no request parameters. Local holds bypass them.
- An overlapping 429 never shortens a wait: the longer wait wins, and a hold that is still on keeps its start. The sender fails a held draft, typing action, or `answerCallbackQuery` at once; other held work waits for the hold without using its attempts (`sender.Call`, design 9.3).
- `Class` values: `ClassNone`, `ClassRateLimited` (429), `ClassParseEntities`, `ClassNotModified`, `ClassEditTargetGone`, `ClassDeleteTargetGone`, `ClassThreadNotFound`, `ClassBlocked` (403), `ClassConflict` (409), `ClassBadRequest` (other 4xx), `ClassUnknownOutcome`.
- Default timeouts: 15 s per call; `GetUpdates` uses its long-poll timeout plus 10 s. The token never appears in errors or logs.
- `WithProxy(*url.URL)` sets a proxy (nil keeps `HTTP(S)_PROXY` and `ALL_PROXY` from the environment). `config.ParseProxy` accepts `http`, `https`, `socks5`, and `socks5h` URLs with a host, and its errors never hold the URL.
- `WithFallback(true)` (with `WithProxy`) keeps a proxy client and a direct client. After 3 `NotSentError` results in a row, calls use the other one; a `NotSentError` is also tried once at once on the other route. Unknown outcomes are never sent again and do not change the route. `WithLogger` gets one info line per switch.
- Dial and TLS handshake time out after 5 s. TCP keepalive is 5 s idle, 3 s interval, 3 probes. The daemon long-polls for 60 s by default (`telegram.long_poll`, 1–60 whole seconds) and retries network failures after 0.5 s to 60 s (API errors: 1 s to 30 s, and `retry_after`). The sender pauses at most 3 s after a request that never left the machine.
- The default transport speaks HTTP/1.1 only, and its connections drop unsent data when they close (`SO_LINGER` 0), so a request that timed out cannot reach Telegram later (design 9.1).
- `tgtest.New(t)` starts an `httptest` server that implements the methods above, keeps chats, topics, and messages in memory (one message number counter per chat, shared by both sides, as Telegram does), records every call with its time, can fail or delay the next calls of a method, can handle a call and then lose its answer (`LoseAnswerNext`), sends the bot its own "topic created" message as an update, and lets a test push updates that a pending `getUpdates` returns at once.

## internal/rex and internal/rex/rextest

```go
func New(bin string) *Client // every call adds --autostart=false; default timeout 10 s
func (c *Client) Whoami(ctx) (Whoami, error)
func (c *Client) Sessions(ctx) ([]Session, error)                  // `rex ls --json` returns {"sessions":[...]}
func (c *Client) Blocks(ctx, session string) ([]Block, error)
func (c *Client) Process(ctx, session, block string) (Process, error)
func (c *Client) ProgramStatus(ctx, session, block string) ([]StatusRecord, error)
func (c *Client) Capture(ctx, session, block string) (string, error) // --trim
func (c *Client) Paste(ctx, session, block, text string) error       // block.event paste, JSON on stdin
func (c *Client) SendKeys(ctx, session, block string, keys ...string) error
func (c *Client) NewSession(ctx, label string, tab Tab) (Started, error)   // `rex new --cwd=… --window=… --interactive --json LABEL -- CMD…`
func (c *Client) NewWindow(ctx, session string, tab Tab) (Started, error)  // `rex window new --session=… --cwd=… --interactive --focus=false --json TAB -- CMD…`
func (c *Client) RenameWindow(ctx, session, window, label string) error   // `rex window rename -s SESSION WINDOW LABEL`
func (c *Client) RenameBlock(ctx, session, block, label string) error     // `rex block rename -s SESSION BLOCK LABEL` (the control panel)
func (c *Client) Events(ctx) (<-chan Event, <-chan error)           // `rex events --all --json`
```

- `Process`: `Foreground ProcInfo`, `Ancestors []ProcInfo`, `Child *ProcInfo`, `LastExit *Exit`; `ProcInfo{PID int, Name, Path, InvokedPath, Argv0, CWD string}`; `Exit{Code int, Error string}` from `{"exit_code":127,"error":"exit status 127"}`, set while a pane stays open after its program ended.
- `Tab{Label, CWD string; Command []string}` and `Started{SessionID, WindowID, BlockID string}`. `NewSession` and `NewWindow` refuse a name that starts with `-` (rex would read it as an option), a relative folder, and an empty command, before running rex. They are never retried: after a failure the tab may exist anyway. `RenameWindow` and `RenameBlock` refuse a tab, a pane, or a name that starts with `-`, and an empty session.
- `StatusRecord{ID, State, Kind, App, EffectiveApp, Title, Msg string; UpdatedAt time.Time; Owner *ProcOwner}`.
- `Event{Type EventType; SessionID, BlockID string; Status *StatusRecord; Received time.Time; Raw json.RawMessage}` with types `SessionCreated`, `SessionRemoved`, `BlockCreated`, `BlockClosed`, `ProgramStatusChanged`, `ProcessChanged`, `PwdChanged`, `TitleChanged`, `OtherEvent`. `progress_report` and client join/leave events are dropped.
- `rextest.New(t)` builds or provides a fake `rex` binary that answers commands from a scenario, logs every call (arguments and stdin), and can stream scripted events.

## internal/metrics

`Collector.Observe` enqueues only a classified event, using a non-blocking send. The queue holds 1,024 observations. The consumer writes UTC five-minute buckets (including quiet coverage), with partial batches at startup and shutdown. Reads combine persisted history with a snapshot of the open bucket without adding the same interval twice. A dropped observation invalidates coverage for the affected flush. Shutdown drains the queue with a bounded wait. Restart and version handoff create independent contributions. No transaction crosses the metrics and delivery stores.

`GET /api/dashboard/summary` returns schema 3 JSON for totals, activity, efficiency, incidents, anomaly state and the chart. Select `range=today|24h|7d|30d` (default 24h) or `day=YYYY-MM-DD`, not both. Ranges are half-open. All instants are Unix milliseconds, durations milliseconds. The server returns effective bounds, zone, resolution, covered time, running version, configured polling wait and last successful flush. Missing event timestamps are zero. An unavailable queue sample is null; unavailable active-agent count is -1. Empty counter maps mean no observations of that category, not evidence of coverage. A point with zero coverage is a gap. A cut bucket at the beginning of a rolling query is excluded rather than apportioned; the effective coverage shows this precision loss. Starts and completions are attributed independently by observation time. The preview is refreshed once per second and is not durable; `last_flush` is the end of the last successful committed batch. Current snapshots are not added to historical counts.

Attempts are grouped by source and method. Each belongs to exactly one of initial, retry or fallback. Outcome and rate-limit counters can describe the same response. Transport cause counts live in `network`, separate from `outcomes`: a send can remain unknown while recording a timeout. A received HTTP response proves connectivity even if a 5xx leaves delivery unknown. Startup restores the last durable outage/recovery evidence without counting it again. Latency is the sum of valid confirmation delays plus disjoint buckets ending at 1, 2, 5, 10, 30, 60, 300 seconds and infinity. Sum the bucket counts for sample size. Read only one resolution per interval. Dashboard reads are limited to two concurrent queries with three-second contexts. Invalid ranges are rejected; an unavailable store does not initiate recovery from the main DB.

Schema 3 adds bounded activity and incident aggregates to the same metrics store. A non-blocking observer records committed turn starts, terminal outcomes, queued visible answers, tool/progress categories, and board decisions. It does not copy transcript keys, raw tool names, arguments or message content. Terminal outcomes (`final`, `error`, `interrupted`) are disjoint members of the completed-turn total. Starts are counted separately. Active turns come from the current gauge, not subtraction of interval totals. Answer counts describe outbox-queued work, not confirmed delivery. Histogram buckets are merged before deriving p50/p95; the open-ended top bucket is reported as `5m+` with its sample count.

Efficiency is computed after aligning traffic and runtime batches by interval and polling configuration. Each batch stores its matched duration and the associated numerator/denominator components before daily aggregation. Only the intersection of traffic and activity coverage contributes. Requests per turn is non-poll attempts divided by completed turns; progress overhead is observed progress HTTP attempts divided by all non-poll attempts; polls per covered hour uses the same matched duration. A measured zero numerator with a positive denominator returns zero. A zero denominator or no matching coverage returns `null` (displayed as `N/A`). Activity totals include history from earlier polling settings, while efficiency remains limited to the current setting. Daily rollups keep aligned components so the ratios can be recomputed rather than averaging earlier ratios. These are aggregate workload ratios, not per-runtime HTTP attribution.

Incident events contain only a timestamp, category, normalized state/method, and bounded count. They are written with the metrics batch and retained under the metrics retention policy. Network incidents start at observed transport failure and resolve only after a normal response. The timeline groups 429 observations by method and five-minute bucket, merges overlapping cooldowns for one method, and keeps chat holds separate. These are proposed display boundaries, not alert rules. Delivery-unknown events track aggregate open counts and committed transitions, not item IDs. Coverage gaps remain unknown, and an open incident that crosses a gap has unknown status and no measured duration until recovery is confirmed. Daily rollups can establish that coverage was incomplete, but not where the missing intervals occurred; they produce a coarse unknown day envelope. Current snapshots can reconcile active outage, hold and unknown-delivery state, but cannot invent an opening or recovery time. Reports clip incidents to their half-open range using UTC duration; the configured timezone controls calendar-day ranges and formatting.

The proposed local anomaly detector reads retained, complete UTC five-minute buckets only. It compares against up to 24 earlier covered buckets at the same `PollMS`, requires 12 samples, and observes a breach when non-poll attempts are at least 20 and at least three times the median (the 20-attempt floor handles a zero median). The first breach is a candidate; the second consecutive breach creates a neutral informational observation. Two consecutive covered normal buckets resolve it. A gap resets the streak; an active observation remains open/unknown rather than recovering. A polling configuration change starts a new baseline and does not close the old state. Daily reports do not replay detail buckets, so anomaly status is unavailable there. These defaults are not calibrated alert rules; anomaly observations do not change dashboard health status, send alerts or Telegram messages, or trigger remediation. User approval is required before adding alerting based on the comparable series, zero-baseline rule, outage start criterion, grouping boundaries or threshold calibration. Synthetic tests do not establish real-world detection accuracy.

## internal/store

SQLite at a path given by the caller. Opens with WAL, `foreign_keys=ON`, `busy_timeout=5000`, and one open connection. Applies migrations from an embedded `schema.sql` and records the version in `kv`. Before migrating an existing database, copies it to `<path>.bak-<version>`.

The schema is design section 10, with these additions:

- `outbox.silent INTEGER NOT NULL DEFAULT 0`.
- `outbox_part.content TEXT NOT NULL` (the text to send), `outbox_part.format TEXT NOT NULL` (`html`, `plain`, `document`, `rich`, or `image`), `outbox_part.filename TEXT` (documents only).
- `thread.muted INTEGER NOT NULL DEFAULT 0`.
- `pane.state_at INTEGER`.

API (every method takes `ctx` first; times are `time.Time`, stored as Unix milliseconds):

```go
func Open(path string) (*Store, error)
func OpenReadOnly(path string) (*Store, error)
func (s *Store) Close() error

// Shared Mini App templates (schema version 6)
Templates(ctx context.Context) ([]Template, error)
SaveTemplate(ctx context.Context, t Template) error
ImportTemplates(ctx context.Context, templates []Template) (imported int, deletedIDs []string, err error)
ReorderTemplates(ctx context.Context, expected, ids []string) error
DeleteTemplate(ctx context.Context, id string) error

// Sessions
UpsertConversation(c Conversation) (Conversation, error)        // by (runtime, native_id)
Conversation(id int64) (Conversation, error)
ConversationByNative(rt agents.Runtime, nativeID string) (Conversation, bool, error)
SetConversationTitle(id int64, title string) error
RecentFolders(limit int) ([]string, error)                       // session folders, most recently used first (session start or pane last seen)

// Panes
UpsertPane(host, block, session, label string, now time.Time) (Pane, error)
SetPaneOccupant(paneID, convID int64, pid int, processName, source string) error // convID 0 = none; keeps last_conversation_id; a session runs in one pane only
SetPaneState(paneID int64, state, kind string, at time.Time) error
SetPaneBusyUntil(paneID int64, until time.Time) error
MarkPaneGone(paneID int64, at time.Time) error
Pane(id int64) (Pane, error)
PaneByBlock(host, block string) (Pane, bool, error)
PaneByConversation(convID int64) (Pane, bool, error)
Panes() ([]Pane, error)                                          // panes that are not gone

// Topics
LinkTopic(chatID, messageThreadID, convID int64, name string, now time.Time) (Thread, error)
TakeOver(threadID, convID int64) error                            // also used for resume
Thread(id int64) (Thread, error)
ThreadByTopic(chatID, messageThreadID int64) (Thread, bool, error)
ThreadByConversation(convID int64) (Thread, bool, error)         // the session's topic, if not closed
CurrentTopicConversation(ctx, threadID, convID int64) (Thread, Conversation, bool, error) // exact current binding for an open topic
Threads(statuses ...string) ([]Thread, error)
SetThreadStatus(id int64, status string) error
SetThreadStatusIf(id int64, expected, status string) (bool, error) // atomic transition; false when status differs
SetThreadName(id int64, name string) error
SetThreadSettings(id int64, mode, verbose string, reasoning, muted bool) error

// Reading transcripts
Cursor(transcript string) (Cursor, bool, error)
SaveCursor(c Cursor) error
CommitBatch(c Cursor, items []OutboxItem) (inserted int, err error) // one transaction: insert-or-ignore items, save cursor
CommitTranscriptBatch(c Cursor, items []OutboxItem, snapshotKey, snapshot string) (int, error) // also commits the tracker snapshot when supplied

// Outbox
Enqueue(item OutboxItem) (id int64, inserted bool, err error)
NextParts() ([]Part, error)       // at most one per topic: the oldest pending part, if the topic has no part in flight
ClaimPart(outboxID int64, part int, floor int64) (bool, error) // floor: the newest message number known before the send; < 0 unknown
MarkPartSent(outboxID int64, part int, tgMessageID int64) error
ReleasePart(outboxID int64, part int) error           // back to pending (429 or a clear error)
MarkPartUnknown(outboxID int64, part int) error
MarkPartFailed(outboxID int64, part int, reason string) error
ResendUnknown(outboxID int64) (int, error)
ResendPart(outboxID int64, part int) (bool, error)      // one unknown part back to pending (the check found it missing)
MarkPartChecked(outboxID int64, part int) error
MarkPartCheckedWithNotice(outboxID int64, part int, notice OutboxItem) error // terminal notice and checked flag together
MarkPartCheckedAndDeleteKey(outboxID int64, part int, key string) error // converted notice: checked and resume-key removal together
PartsToCheck() ([]Part, error)                          // unknown, not checked; floorless parts still need a notice
Part(outboxID int64, part int) (Part, error)
RecoverSending() ([]Part, error)                      // at start: sending -> unknown
OutboxRow(id int64) (OutboxRow, error)

// Message numbers (table seen_message, schema version 3)
NoteMessage(chatID, messageID int64, at time.Time) error
MaxMessage(chatID int64) (int64, bool, error)
UnseenBetween(chatID, lo, hi int64) (int64, error)      // numbers strictly between lo and hi not seen

// Progress messages
Progress(threadID int64) (Progress, bool, error)
SaveProgress(p Progress) error
DeleteProgress(threadID int64) error
AllProgress() ([]Progress, error)

// Alerts
CreateAlert(a Alert) (int64, error)
SetAlertMessage(id, tgMessageID int64) error
SetAlertState(id int64, state string) error
Alert(id int64) (Alert, error)
OpenAlerts(threadID int64) ([]Alert, error)
AllOpenAlerts() ([]Alert, error)                       // all topics, for reminders

// Incoming updates
InsertInbound(in Inbound) (bool, error)               // false when update_id exists
InsertInboundIf(in Inbound, condKey, condValue string) (bool, error) // false when the condition no longer holds
SetInboundState(updateID int64, state, reason string, at time.Time) error
SetInboundStateIf(updateID int64, state, reason string, at time.Time, from ...string) (bool, error) // false when the row moved on
QueuedInbound(threadID int64) ([]Inbound, error)     // state queued, oldest first
RecoverTyping(at time.Time) ([]Inbound, error)       // at start: typing -> unknown
DeliveredSince(threadID int64, since time.Time) ([]Inbound, error) // delivered, not yet acked
AckInbound(updateID int64, eventKey string) error

// Small values
Get(key string) (string, bool, error)
Set(key, value string) error
Delete(key string) error
UpdateKV(set map[string]string, deleteKeys []string) error // one transaction; deletes first, so a key in both ends set

// Latest desired reaction per Telegram message (kv-backed; seven-day recovery)
type PendingReaction struct { ChatID, MessageID int64; Emoji string; UpdatedAt time.Time }
SavePendingReaction(ctx context.Context, r PendingReaction) error
PendingReactions(ctx context.Context, since time.Time) ([]PendingReaction, error)
DeletePendingReaction(ctx context.Context, r PendingReaction) error

// Owner-reviewed Automations (schema version 9)
SaveAutomationDraft(ctx context.Context, d automation.Definition) (bool, error)
Automation(ctx context.Context, owner int64, id string) (automation.Definition, error)
EnableAutomation(ctx context.Context, owner int64, id string, revision int64, now time.Time) (bool, error)
EnableEventAutomation(ctx context.Context, owner int64, id string, revision int64, now time.Time, baseline automation.Observation) (bool, error)
StopAutomation(ctx context.Context, owner int64, id string, revision int64, deleteItem bool) (bool, error)
ClaimClockRun(ctx context.Context, owner int64, id string, revision int64, now time.Time) (automation.Run, bool, error)
ObserveAutomation(ctx context.Context, owner int64, id string, revision int64, sample automation.Observation, now time.Time) (automation.Run, bool, error)
CompleteAutomationRunForOrigin(ctx context.Context, owner int64, id, state, result string, notice *OutboxItem) (completed, queued bool, err error)
AutomationInbox(ctx context.Context, owner, origin int64) ([]automation.Run, error)
UnknownAutomationRun(ctx context.Context, owner int64, id string) (*automation.Run, error)
AutomationRuns(ctx context.Context, owner int64, id string, limit int) ([]automation.Run, error)
DeferAutomationPoll(ctx context.Context, owner int64, id string, revision int64, now time.Time) error
ResolveUnknownAutomationRun(ctx context.Context, owner int64, automationID string, revision int64, runID string) (bool, error)
AutomationDefinitions(ctx context.Context, owner int64) ([]automation.Definition, error)
DueAutomationDefinitions(ctx context.Context, owner int64, now time.Time) ([]automation.Definition, error)

// Housekeeping
Prune(now time.Time) error
CheckInvariants() error
```

- `OutboxItem{ThreadID int64; Key, Kind string; Parts []PartContent; Silent, Skip bool}` with `PartContent{Content, Format, Filename string}`. `Skip` inserts the row as `skipped` (for echoes).
- `Part{OutboxID int64; Part int; ThreadID, ChatID, MessageThreadID int64; Kind string; Content, Format, Filename string; Silent bool; State string; TGMessageID int64}`.
- Row states derive from parts: `sent` when all parts are sent, `unknown` when any is unknown, `failed` when any failed, else `pending`.
- `NextParts` order: within a topic, rows by `id`, parts by index. Rows that are `unknown` or `failed` do not block later rows. One ranked pass selects the oldest pending part per topic; a topic with any sending part is excluded, without rescanning the backlog for each candidate.

## internal/tail

```go
type Position struct{ Offset int64; DevIno string }
type Line struct{ Data []byte; Offset int64 }
type Batch struct{ Lines []Line; End Position; Reset bool; Skipped int }
func Follow(ctx context.Context, path string, start Position, opts Options) *Follower
func (f *Follower) Batches() <-chan Batch
func (f *Follower) Err() error
func (f *Follower) Close()
func Scan(path string, fn func(Line) error) (Position, error) // reads the whole file once (backfill, end position)
func DevIno(fi os.FileInfo) string
```

- `Options{Poll time.Duration (default 1 s); MaxLine int (default 8 MiB)}`.
- Waits for a missing file. Reads only complete lines and keeps a partial last line until its newline arrives. A replaced file (new `DevIno`) or a shorter file restarts at 0 and sets `Reset`. Lines over `MaxLine` are skipped and counted in `Skipped`. Uses fsnotify plus the poll.

## internal/turn

Pure. One `Tracker` per topic. Times come from the caller.

```go
type State string // "idle", "working", "done", "blocked", "error"
type Settings struct{ Mode, Verbose string; Reasoning, ShowMacPrompts, MacNotice bool } // Mode: progress|block|final; Verbose: off|on|full
type Config struct {
	ProgressDelay, AnswerGrace, StoppedGrace, SummaryAfter time.Duration // 5s, 5s, 2s; SummaryAfter is configured per display
	Redact                                                  func(string) string
}
func New(cfg Config, s Settings) *Tracker
func (t *Tracker) SetSettings(s Settings)
func (t *Tracker) Event(ev agents.Event, echo bool, now time.Time) []Action // echo: a prompt that came from Telegram
func (t *Tracker) SteeredPrompt() // the Telegram prompt joined an already-working turn
func (t *Tracker) State(st State, now time.Time) []Action
func (t *Tracker) Tick(now time.Time) []Action
func (t *Tracker) ProgressGone()                                             // the progress message was deleted outside rex-tg
func (t *Tracker) Snapshot() Snapshot
func Restore(cfg Config, s Settings, snap Snapshot) *Tracker
```

Actions: `Post{Key, Kind, Markdown, HTML string; Silent bool}` (Kind: answer, block, tool, output, prompt, reasoning; HTML overrides Markdown when set), `ShowProgress{HTML}`, `NormalizeProgress{HTML}` (one edit per recovery for an active rich message restored from an older version; a later restart may safely repeat it), `FinishProgress{HTML}`, `RemoveProgress{}`, and for the Mac hold (design 8.4a) `MacNotice{HTML}` (post the notice once, silently, then edit it), `MacBack{}` (stop editing it), and `HeldAnswer{Key, Markdown}` (keep it for `📄 Last answer`; do not post it).

With `MacNotice` on, a prompt typed on the Mac (not an echo, not `Auto`) starts a hold. A turn that starts during a hold posts nothing and shows no typing or progress; its end updates the notice. An echo ends the hold, and the rest of its turn is shown. A turn that already shows progress, or that has an echo, is never held. The hold is part of the `Snapshot`.

Behavior is design sections 4.4 and 8.1–8.5: after `ProgressDelay` without an answer, progress mode shows one static `⏳ Working…` message. It contains no agent text or tool details, is never edited or reposted during normal operation, and makes no Telegram typing-action calls. Recovery emits one `NormalizeProgress` action for an active rich message from an older version. The snapshot keeps the old `LastHTML` until the turn ends, so another restart may repeat this idempotent edit if needed. At turn end, a retained message becomes a short summary, or is deleted for a short answered turn under `SummaryAfter`. A final answer is posted at once. After a Telegram prompt delivered while a turn is already working, the first non-final assistant text is posted as a separate answer; the static progress remains unchanged. On `idle` or `done` without an answer, the tracker waits `AnswerGrace`; then it posts the last unposted commentary as the answer, if there is one, and finishes the progress message. The summary does not include agent text.

## internal/install and extensions

```go
type Paths struct{ Home, Binary, ClaudeSettings, CodexHooks, PiExtension, ClaudeSkill, SharedSkill, LaunchAgent, Label, LogDir string }
func DefaultPaths(home, binary string) Paths
func InstallClaude(p Paths) (Change, error); func UninstallClaude(p Paths) (Change, error)
func InstallCodex(p Paths) (Change, error);  func UninstallCodex(p Paths, force bool) (Change, error)
func InstallPi(p Paths) (Change, error);     func UninstallPi(p Paths) (Change, error)
func InstallClaudeSkill(p Paths) (Change, error); func UninstallClaudeSkill(p Paths) (Change, error)
func InstallSharedSkill(p Paths) (Change, error); func UninstallSharedSkill(p Paths) (Change, error)
func InstallLaunchd(p Paths, load bool) (Change, error); func UninstallLaunchd(p Paths, unload bool) (Change, error)
func Inspect(p Paths) (Report, error)
var ErrWouldShiftTrust error
type Change struct{ Path string; Changed bool; Backup, Note string }
```

- Hook command string: `<Binary> hook <runtime>`, which identifies rex-tg's entries exactly.
- Claude events: `SessionStart`, `UserPromptSubmit`, `Stop`, `PermissionRequest`, `Notification`, `SessionEnd`. Codex events: `SessionStart`, `UserPromptSubmit`, `Stop`, `PermissionRequest`, appended at the end of each list.
- Edits use gjson/sjson; atomic write through a temporary file in the same folder and rename; re-read before writing and retry when the file changed; backups `<file>.rex-tg-bak-<time>`, keeping the 5 newest. A backup is published with an atomic hard link, so concurrent installers cannot overwrite a backup with the same name. File mode is preserved.
- The pi extension source is `extensions/pi/rex-tg.ts`, embedded by package `extensions` (`extensions.PiExtension`), with the placeholder `__REX_TG_BIN__` replaced by the binary path.
- The portable skill source is `extensions/skills/rex-tg/SKILL.md`, embedded as `extensions.RexTgSkill`. Install writes it to Claude Code's personal skills folder and to the shared Codex/Pi skills folder. It refuses to replace an unmarked file, backs up managed updates and removals, and uninstalls the shared copy only after both consumer integrations are gone.

## Hook spool format

`rex-tg hook <runtime>` writes one file per call to `~/.local/state/rex-tg/spool/`, named `<unix-nanos>-<pid>-<random>.json`, through a temporary file and rename, mode 0600:

```json
{"runtime":"claude","event":"SessionStart","at":"2026-11-11T03:12:54.486Z","rex_session":"session:…","rex_block":"block:…","payload":{ "…": "the hook's stdin JSON" }}
```

For pi, the extension sends this stdin payload: `{"hook_event_name":"session_start","reason":"startup","session_file":"…","previous_session_file":"…","target_session_file":"…","cwd":"…","session_id":"…"}`.

## Wave 2 packages

### internal/config

```go
type Duration struct{ time.Duration }            // TOML text such as "2s"
type Answer struct{ Label string; Keys []string }
type RuntimeInput struct {
	Launch          []string // what /new runs: pi ["pi"], claude ["claude"], codex ["codex"]; must not be empty
	PasteEnterDelay Duration
	InterruptKeys   []string
	WhileWorking    string   // steer, queue, unknown
	AllowUnknownPermissionAnswers bool // explicit opt-in for unknown permission screens; false by default
	Answers                       []Answer // explicit fallback choices; empty and ignored without the opt-in
}
type Config struct {
	Telegram struct{ APIBase, Proxy string; Fallback bool; RatePerSecond float64; RateBurst int; LongPoll Duration }
	Rex      struct{ CLI string; ScanInterval Duration; NewSession string } // NewSession: the session for /new, default "rex-tg"
	Agents   struct {
		PiArgv0, ClaudeArgv0, ClaudeExecGlob, CodexNames []string
		Pi, Claude, Codex                                RuntimeInput
	}
	Display struct {
		Mode string
		Backfill, TurnImages int
		ShowMacPrompts, MacNotice, ShowChanges bool
		ProgressDelay Duration
		ProgressEditInterval Duration // accepted for compatibility; ignored
		QuickReplies []string
	}
	MiniApp struct{ URL, Listen string; AnswerPreview int; Files, Changes bool } // URL empty disables Telegram Mini App; local Board is still loopback-only
	Alerts  struct{ RemindAfter Duration; Reminders int } // 10m, 3; 0 turns reminders off
	Input   struct{ QueueExpiry, JoinWindow, JoinWindowLong, BusyAfterTyping Duration; MaxUploadMB int }
	Voice struct {
		EnableSTT, AutoProcessSTT, DisableSTT bool
		HexCLI, Language                    string
	} // local Hex speech-to-text; defaults on, setup is offered when Hex is missing
	State   struct{ Dir string }                        // default ~/.local/state/rex-tg
}
func Default(home string) Config
func Load(path, home string) (Config, error) // a missing file gives the defaults; unknown keys are an error
func (c Config) DBPath() string; func (c Config) SpoolDir() string; func (c Config) LogDir() string; func (c Config) UploadDir() string; func (c Config) LockPath() string
func (c Config) Input(rt agents.Runtime) RuntimeInput
```

Defaults come from design section 12 and the spikes: `ClaudeArgv0 ["claude", "cux"]` (cux runs claude as its child, so cux is the pane's foreground process); `Rex.NewSession "rex-tg"`, which must be a name that Rex takes (not empty, no leading `-`, no control characters, at most 128 characters); fallback answers are empty for pi, Claude, and Codex, so an unknown prompt gains no guessed buttons; every runtime `PasteEnterDelay 300ms`, `InterruptKeys ["escape"]`; `WhileWorking` steer for all three; `Telegram.Fallback` true; `Display.ShowChanges` true; `Display.QuickReplies` `Continue`, `Yes`, `Run tests`, `Commit`; `MiniApp.Listen "127.0.0.1:8770"`, `MiniApp.AnswerPreview` 3000, `MiniApp.Files` true.

### internal/registry

Owns panes, sessions, and agent state. It is not pure: it reads Rex through an interface and writes through `*store.Store`, and it returns `Change` values that the daemon acts on.

```go
type Rules struct{ PiArgv0, ClaudeArgv0, ClaudeExecGlob, CodexNames []string }
type RexAPI interface {
	Sessions(ctx context.Context) ([]rex.Session, error)
	Blocks(ctx context.Context, session string) ([]rex.Block, error)
	Process(ctx context.Context, session, block string) (rex.Process, error)
	ProgramStatus(ctx context.Context, session, block string) ([]rex.StatusRecord, error)
}
type HookReport struct{ Runtime agents.Runtime; Event string; At time.Time; RexSession, RexBlock string; Payload json.RawMessage }
func ParseSpool(data []byte) (HookReport, error)
func Detect(rules Rules, p rex.ProcInfo) (agents.Runtime, bool)
func AgentInFront(p rex.Process, pid int, name string) bool

type Options struct{ Host, Home string; Rules Rules; Adapters map[agents.Runtime]agents.Adapter; Now func() time.Time; Logger *slog.Logger }
func New(st *store.Store, rx RexAPI, opt Options) *Registry
func (r *Registry) Hook(ctx context.Context, rep HookReport) ([]Change, error)
func (r *Registry) RexEvent(ctx context.Context, ev rex.Event) ([]Change, error)
func (r *Registry) Scan(ctx context.Context) ([]Change, error)
func (r *Registry) TranscriptSignal(ctx context.Context, convID int64, sig Signal) ([]Change, error) // from the daemon's tailers
func (r *Registry) Agents(ctx context.Context) ([]AgentView, error)                              // for /agents
func (r *Registry) Ready(ctx context.Context, paneID int64, now time.Time) (bool, string, error)  // may a waiting message be typed now? reason when not
func (r *Registry) MarkTyped(ctx context.Context, paneID int64, now time.Time) error              // starts the busy time after typing

type Signal struct{ State, Kind string; At time.Time } // State: working, idle, done, blocked, error
type AgentView struct{ Pane store.Pane; Runtime agents.Runtime; Conversation *store.Conversation; Resolution string /* hook, scan, guess, unresolved */; Thread *store.Thread }
type ChangeKind string // see below
type Change struct {
	Kind           ChangeKind
	PaneID, ConversationID, ThreadID int64
	State, StateKind, Msg string // StateChanged, Blocked
	Divider        string        // TakeOver, Resume: for example "claude · new session (clear)"
	Start          TailStart     // where the tailer for ConversationID starts
}
type TailStart struct{ FromStart, AtEnd, Backfill bool } // FromStart: byte 0; AtEnd: end of file (with Backfill: post the last N final answers)
```

Change kinds: `SessionStarted` (a resolved session now runs in a pane), `SessionStopped` (it left the pane), `TakeOver`, `Resume`, `ResumeBusy` (resumed while its topic is live elsewhere; no topic change), `TopicOffline`, `TopicLive`, `StateChanged`, `PaneGone`.

Rules (design sections 4.4, 6, and 7): detection by foreground process (pi `argv0`, Claude `argv0`/invoked path basename or executable under the glob, Codex name), never by the status `app`; hook reports accepted only when the pane's foreground process is the reporting runtime; a report with `REX_BLOCK` but no `REX_SESSION` resolves its session from the stored pane or Rex's block lists; nested transcripts ignored (`Adapter.IsSubagentTranscript`); PID plus name identity; one pane per session; the guess resolver with `TranscriptCandidates`; unresolved when ambiguous; take-over, resume, resume-busy, and resume under a new ID; the tail start table; state merge (newest signal wins, a prompt or `UserPromptSubmit` means working even after a stale `done`, delivery needs an idle/done signal newer than the last working signal, the newest Rex error (or settled idle/done), owned by the pane's PID and process name and while registry readiness remains error or ready, permits queued recovery input after rechecks at preparation and before paste/Enter, silence never counts as idle, blocked blocks delivery); `MarkTyped` sets `busy_until = now + BusyAfterTyping`, cleared by a working signal or a prompt.

Hook payload fields: Claude and Codex `session_id`, `transcript_path`, `cwd`, `hook_event_name`, `source` (SessionStart: startup, resume, clear, compact), `notification_type` (Claude `Notification`: `permission_prompt` means blocked); pi `hook_event_name` (session_start, session_shutdown, agent_start, agent_settled, legacy agent_end), `emitted_ms` (Pi event time before spawning the hook; required for settlement), `reason` (startup, reload, new, resume, fork), `session_file`, `previous_session_file`, `target_session_file`, `cwd`, `session_id`.

### internal/inbound

Pure helpers for incoming messages.

```go
type RouteKind int // RouteCommand, RouteAgentText, RouteIgnore
type Route struct{ Kind RouteKind; Command, Args, Text string }
func RouteText(text string, inTopic bool, botUsername string) Route // design D15 and section 8.7
func SlashCommand(text string) bool // "/name …" for the agent: its 👍 comes once typed (design 8.10)

type Action int // ActText, ActSendNow, ActForce, ActKeys, ActPromptAnswer, ActReadOnly
type Facts struct{ FromOwner, OwnerChat, TopicLive, PaneExists, AgentInFront, PromptOpen, AlertMatches, Paused bool }
func Check(a Action, f Facts) (ok bool, reason string) // the action × checks table in design section 9.5; Paused blocks every typing action

type Joiner struct{ /* … */ }
func NewJoiner(window, longWindow time.Duration, longChars int) *Joiner
func (j *Joiner) Add(threadID, updateID int64, text string, at time.Time)
func (j *Joiner) Due(now time.Time) []Joined // Joined{ThreadID int64; UpdateIDs []int64; Text string}

func Normalize(s string) string
func Hash(s string) string
type Delivered struct{ UpdateID int64; BodyHash, Body string; DeliveredAt time.Time }
func MatchEcho(prompt string, at time.Time, delivered []Delivered) (int64, bool) // hash within 10 min, else 40-character prefix within 30 s
```

The authoritative [Telegram command inventory and scope rules](architecture.md#telegram-commands) track `internal/inbound/route.go`. Main/global commands also work in linked topics. `/cmd@<botUsername>` is the same command; a command addressed to another bot is ignored.

### internal/sender

The only component that writes to Telegram. It owns the rate budget and the priorities of design section 9.3.

```go
type Options struct{ RatePerSecond float64; Burst int; Now func() time.Time; Logger *slog.Logger; CheckDelay time.Duration; Markup func(store.Part) *telegram.InlineKeyboardMarkup; Keyboard func(store.Part) *telegram.ReplyKeyboardMarkup; PolledSince func(time.Time) bool; EditsPerMinute float64 } // CheckDelay default 60 s; Keyboard: the reply keyboard of an HTML or plain part without buttons; EditsPerMinute: the chat-wide budget of progress edits, default 20 with burst 3 (`editBurst`); the daemon leaves it at the default
func New(st *store.Store, tg *telegram.Client, opt Options) *Sender
func (s *Sender) Run(ctx context.Context) error // until ctx ends
func (s *Sender) Wake()                         // new outbox rows exist
func (s *Sender) Progress(threadID int64, op ProgressOp)  // static progress uses Show, Finish, and Remove; legacy Edit/Repost remain supported
func (s *Sender) React(chatID, messageID int64, emoji string)
func (s *Sender) Typing(chatID, threadID int64)          // dropped when no budget is free
func (s *Sender) TryEdit(fn func(context.Context, *telegram.Client) error) error // one budgeted attempt; caller owns retry
func (s *Sender) Call(prio Priority, fn func(ctx context.Context, tg *telegram.Client) error) error // other calls (topics, alerts, callback answers), waits for the result
func (s *Sender) Events() <-chan Event // Event{Kind: ThreadGone|Blocked|Conflict|PartUnknown; ThreadID, OutboxID int64; Part int}
func (s *Sender) Recover(ctx context.Context) error // at start: sending parts become unknown; unknown parts with a floor are checked
```

Rules: outbox parts per design section 9.1 (claims with the floor, parse-error fallback to plain text, 429 waits, an unknown part is checked against the chat's message numbers and sent again only when they prove it never arrived, else a notice with key `notice:unknown:<outbox id>:<part>` or the check's note edited into it, row state from parts), documents through `SendDocument`, muted topics send answers silently, progress messages through the `progress` table (static Show, Finish as the final summary edit, Remove for short turns; an unknown Show is never retried), edits and deletes retried with backoff. The sender retains legacy Edit and Repost operations, but the turn tracker does not produce them.

Automatic board and name edits use `TryEdit`. Each target tracks its last rejected digest or name in memory. A permanent rejection stops that value. A temporary failure backs off from 5 seconds, doubling between attempts, up to six attempts per value. A new value still respects the wait. One worker per topic reads the current binding and merges concurrent sync requests. Progress and reactions use up to six attempts with exponential backoff. A long hold costs no attempts. These limits never release or abandon an outbox answer.

After a short chat pause or a hold, the first request gets at most one token. This includes a stored hold that expired while the daemon was down. A 429 with a success body still imposes the wait, but delivery stays unknown. The bucket then refills normally. Calls outside the chat hold have separate in-memory waits per method, including file downloads. A 429 uses the longer of the Bot API delay and the HTTP `Retry-After` header.

Holds and the edit budget: a short 429 pauses the bucket for its `retry_after` (`pauseBucket`). A hold does not pause the bucket (`pauseFor`, `APIError.Held`). During a hold, a part of a topic waits in `partHold`, a job waits in its `notBefore`, and a progress operation waits in `requeue`, each until the hold ends (`execute`, `takeHeld`). `Call` fails a held draft or `answerCallbackQuery` at once, and `Typing` drops its action. Legacy progress `Edit` operations take a token of the edit budget; static turn progress produces none, and the final summary edit is not counted. After a 429 from Telegram, the budget runs at half rate for an hour (`slowAfter429`, `slowUntil`). The client's own refusals (`APIError.Local`) do not restart that hour.

## Wave 3 packages

### internal/keychain

```go
var ErrNotFound error
func Get(ctx context.Context, service, account string) (string, error) // security find-generic-password -s -a -w
func Set(ctx context.Context, service, account, secret string) error    // through `security -i` with the command on stdin, so the secret never appears in argv
func Delete(ctx context.Context, service, account string) error
```

The token lives under service `rex-tg`, account `bot-token`.

### internal/daemon

```go
type Options struct {
	Config    config.Config
	Token     string
	Home      string
	Logger    *slog.Logger
	Rex       *rex.Client                     // nil: rex.New(Config.Rex.CLI)
	Telegram  *telegram.Client                // nil: telegram.New(Token, telegram.WithBaseURL(Config.Telegram.APIBase))
	Now       func() time.Time                // nil: time.Now
	ProcStart func(pid int) (time.Time, error) // nil: the registry default
	Timing    Timing                          // zero values: the production waits
	HasProgram func(name string) bool         // nil: the PATH, ~/.local/bin, /opt/homebrew/bin, /usr/local/bin (cux for /new); tests set it
	SelfPath  string                          // the binary launchd starts (install.StablePath); replaced: Run returns ErrUpdated; empty: off
}
var ErrAlreadyRunning error
var ErrUpdated error // the CLI refreshes the managed LaunchAgent; exit 75 is the fallback (design 9.6)
func Run(ctx context.Context, opt Options) error                                   // until ctx ends
func NewPairingCode(ctx context.Context, st *store.Store, now time.Time) (string, error) // used by `rex-tg login`
func Unpair(ctx context.Context, st *store.Store) (bool, error)                    // used by `rex-tg unpair`; reports whether an owner was paired
```

KV keys: `owner_user_id`, `owner_chat_id`, `bot_username`, `tg_offset`, `paused`, `pairing_code_hash`, `pairing_expires_at`, `pairing_attempts`, `turn:<thread id>` (the turn tracker snapshot as JSON; the sender owns the `progress` rows), `topic_close_pending:<thread>` (Telegram did not confirm a close that may be retryable; retry on next start), `mac_notice:<thread>` and `mac_answer:<thread>` (the Mac hold, design 8.4a), `agents_board` (`<chat>:<message>:<digest>` for the live `/agents` list, 8.7; old entries without a digest reconcile once), `remind:<alert>` (`<count>:<chat>:<message>` of an alert's newest reminder, 8.6), `telegram_hold` (JSON `{method, since, until}` of a Telegram wait, from the client's `OnHold`; deleted when the wait ends, before its note is sent, design 9.3).

Periodic work in the tick, each in its own file: `tickBoard` (`board.go`: recheck the local list on changes and every `Timing.BoardRefresh`; space automatic edits by `Timing.BoardEdit` and skip them if the digest of age-free text and buttons matches), `tickReminders` (`reminders.go`: every `Timing.RemindCheck`), `checkHoldEnd` (`hold.go`: once a Telegram wait has ended, one silent note goes to the main chat; the wait is forgotten before the note is sent, so a note that fails is not sent again), and `checkUpdate` (`selfupdate.go`: every `Timing.UpdateCheck`; stops only while `delivering` and `busy` are empty).

`Run` does, in order: take the instance lock (`syscall.Flock` on `Config.LockPath()`, fail with `ErrAlreadyRunning`); open the store; `tg.OnHold(d.noteHold)`; `loadPending`; `restoreHold` (a Telegram wait kept by an earlier run goes back into the client, so no posting request is sent until it ends); `sender.Recover`; `store.RecoverTyping` with one notice per row ("Your message may be in the input box without Enter. Check with /screen."); `getMe` (save `bot_username`; log a warning when `has_topics_enabled` is false); `setMyCommands`; post the reply keyboard note to the main chat and to every open topic (outbox key `keyboard:<version>`) once per keyboard version (KV `reply_keyboard`, set before the send); restore tailers and turn trackers for live topics; start the sender and mark offline or persisted pending topics for closure before the registry scan, then start the Rex event stream (restart with backoff; drain events and errors together, and request a scan immediately after a drop), the spool watcher (fsnotify plus a 1 s poll on `Config.SpoolDir()`), the scan ticker, the `getUpdates` loop, and a 250 ms tick; then run one core loop that handles everything below. Only the core loop changes state, so no locks are needed beyond the store's.

Flows (design sections in brackets):

1. **Registry changes** [6, 7]: `SessionStarted`/`TakeOver`/`Resume` start or restart the tailer of that session at its `TailStart`. With `agents.auto_open_topics` on, `rex-tg new` records the confirmed block ID under the launch lock. The first registration consumes this one-use request under the same lock. Only a new conversation with a fresh process after daemon startup and a request under five minutes old opens automatically; sessions already running at startup stay manual. For a linked topic, the daemon posts the divider (`── <Divider> ──`, kind `divider`, key `divider:<thread>:<conv>:<n>`) and the backfill (the last `Display.Backfill` final answers from `tail.Scan` through the adapter, kind `backfill`, with their own event keys so nothing repeats). `TopicOffline` queues a stop notice, ends the turn, and stops the tailer. It waits for the stopped-turn grace period and any in-flight paste, then calls `closeForumTopic` at `PriorityEdit`, after higher-priority outbox messages, and closes the local thread when that call finishes. Telegram history and unknown outbox parts remain. Retryable or uncertain close failures stay pending for the next start; a permanent Bad Request clears the retry marker. `TopicLive` posts "🟢 agent is running again" only when termination cleanup is not in progress. `StateChanged` goes to the topic's turn tracker; `blocked` with kind `permission` or `question` opens an alert, as does an untyped state only when its screen parses as a question or explicit Yes/No confirmation; leaving `blocked` closes the topic's open alerts (buttons removed, state `gone` or `answered`). `PaneGone` makes the topic offline.
2. **Transcript lines** [4.2, 6, 9]: each batch is parsed with the session's adapter (`LineContext{SessionID, Offset, CWD}`); after a `Reset` batch, events whose `At` is at or before `cursor.LastEventAt` are dropped; a `UserPrompt` is checked with `inbound.MatchEcho` against `store.DeliveredSince` (an echo acks the inbound row, reacts 👍, and goes to the tracker with `echo=true`; an exact already-acknowledged event key keeps that classification on replay); events go to `turn.Tracker.Event`; prompts and answers also go to `registry.TranscriptSignal`; tracker `Post`s become outbox items (Markdown through `format.Redact` and the shared Telegram HTML renderer; more than 4 parts become one `.md` document; `HTML` posts are one part; legacy `rich` outbox parts from older versions remain supported); all items of a batch, the new cursor, and the candidate tracker snapshot go through one `store.CommitTranscriptBatch`; a failed commit discards the cloned tracker and replays from the durable cursor; progress actions go to `sender.Progress`; `Typing` goes to `sender.Typing` only for the topic used last. The tracker snapshot is committed with each batch and saved separately after ticks that change it. Backfill items and their end cursor also commit together; a restarted live topic without a cursor retries its configured backfill.
3. **Telegram updates** [8.7, 8.8, 9.5, 11]: each update is stored with `store.InsertInbound` before `tg_offset` moves past it. Before pairing, only `/start <code>` is handled (hash compare, 10-minute expiry, 5 attempts; success saves the owner and answers "Paired"). After pairing, updates from anyone else are dropped. The main chat handles `start`, `agents` (registry `Agents` with buttons: `o:<pane id>` to open, or a URL button to `https://t.me/<bot>/<message_thread_id>` when the session has a topic), `attach` (in a Telegram topic, list resolved sessions with no open topic), `topics`, `status`, `pause`, `unpause`, `help`. A topic message is looked up with `store.ThreadByTopic`; unknown or closed topics answer that `/attach` links an available agent here, or `/agents` opens a new topic; text goes through `inbound.RouteText`; agent text goes to the `inbound.Joiner`; commands run as in design 8.7 (`info`, `last` → post the newest Mac-held answer with its original outbox key, `screen` with redacted capture in `<pre>`, `approve`, `deny`, `esc`, `interrupt`, `key`, `force`, `model`, `effort` (daemon/controls.go), `mode`, `verbose`, `reasoning`, `resend` → `store.ResendUnknown`, `unlink`, `mute`, `unmute`, `help`). Edited messages answer "Edits are not sent to the agent." Every callback query is answered.
4. **Typing** [4.3, 9.5]: joined text becomes a queued inbound message (the first update carries the text; the others are marked done); if the pane is not ready (a working agent counts as ready for a steerable row when `InputSettings.WhileBusy` is "steer": kind text, file, or voice, not starting with `/` or `!`; kinds `control` and `note` never steer), and the row has waited `Timing.WaitNotice`, answer with the waiting notice, whose text names the reason ("⏳ Waiting until the agent is idle.", "… the prompt is answered.", "… for the agent to take your last message."), with `⚡ Send now` (`s:<update id>`) and `✖ Cancel` (`c:<update id>`). The notice's chat and message number are kept in kv (`wait_notice:<update id>`); when the message reaches a final state (`forget`), the notice is deleted, or loses its buttons when Telegram refuses the delete. `✖ Cancel` edits it to "✖ Cancelled" instead. On each tick, for each topic with queued messages, the oldest one is delivered when `registry.Ready` says yes (or only `ReasonWorking` for a steerable row) and `inbound.Check` passes: state `typing`; when the agent works (steer or `⚡ Send now`), `rex.Capture` before the paste and before the submit key, and a prompt on the screen stops it; `rex.Paste`, wait `InputProfile.PasteEnterDelay`, `rex.SendKeys(submit)`, state `delivered`, `registry.MarkTyped`. Ordinary text gets no reaction yet; a transcript echo acks it and sends 👍 (flow 2). Slash commands that do not echo get 👍 after typing. The prepared topic, conversation, pane, and PID are revalidated after external reads and before Vim keys, paste, and submit; unlink cancels the delivery context. `Send now` never bypasses idle-only controls or notes. A refused message gets 👎 and a reply with the reason. A message older than `InputSettings.QueueExpiry` expires with a reply. The facts for `inbound.Check` come from the store, the registry, `rex.Process` with `registry.AgentInFront`, and the open alerts.
5. **Alerts** [8.6]: capture the pane, read the last 40 lines, and parse an active prompt. Offer only its recognized choices, including the printed Codex key, Claude's tick/Next/Chat actions, or Pi's cursor rows. If the parser cannot identify the controls, post a redacted no-button alert; only `Config.Input(rt).Answers` with `AllowUnknownPermissionAnswers` set may add fallback choices to an explicitly typed permission screen, and both defaults are off/empty. An untyped screen gets action buttons only when it parses as a question or explicit Yes/No `Do you want to proceed?` confirmation. Store the alert with the SHA-256 of the prompt lines, post it through `sender.Call(PriorityAlert, …)` with buttons `a:<alert id>:<index>`. A button press checks the owner, captures again and compares the hash, sends the keys, marks the alert answered, and removes the buttons. `/approve` requires a clear one-time Yes/Allow choice; `/deny` chooses Esc or a safe refusal.
6. **Opening or attaching a topic** [4.1]: the `o:<pane id>` button resolves the pane's session (an unresolved pane answers "Waiting for the session file…"); `createForumTopic` through `sender.Call`; `store.LinkTopic`; the intro card (design 8.7); the backfill; the tailer starts at the end of the file; a turn tracker is created with the topic's settings. `/attach` in an unlinked, offline, or closed Telegram topic lists resolved sessions whose `AgentView.Thread` is nil. The selected pane and conversation are refreshed, then `store.AttachToTopic` transactionally creates or reopens that Telegram topic's local link; it refuses a live target, a conversation currently attached elsewhere, a pane that changed, or a target topic with a message already in flight. Reopening fails old pending outbox parts before making the topic live. The core clears any pending-close marker, applies the configured display mode, resets the old turn snapshot, queues a link card with the reply keyboard, and starts a backfill tailer. It does not create a Telegram topic or type into Rex.
7. **Sender events and deleted-topic checks**: `ThreadGone` triggers a separate `editForumTopic` check. Opening a linked topic also checks it. The 30-second name sync only edits changed names. It never polls for deletion. Checks use `PriorityEdit`, below answers and alerts. Exact deletion results persist a marker and conditionally detach only the still-current topic/conversation pair; no replacement topic is created. Rex's `rex block close --help` offers only block targeting with optional session or window scope, not an atomic instance, occupant-generation, or PID guard. This compatibility blocker means the linked Rex pane stays open. `TOPIC_CLOSED`, invalid IDs, and uncertain results never close the pane. `Blocked` and `Conflict` stop the daemon with an error after logging.
8. **Housekeeping**: `store.Prune` once a day; spool files older than 24 h are deleted; uploads older than 7 days are deleted.
9. **Starting an agent** [8.7]: `/new [agent [folder]]` and its buttons (`nw:<token>:a:<agent>`, `nw:<token>:d:<index>`, `nw:<token>:x`). The agents are pi, claude, and codex, with their `launch` commands, and cux (runtime Claude, command `cux`) when `HasProgram("cux")`; the request keeps the list that its buttons show. The core keeps each request in memory under a random 12-character token, from before its question is sent, and ends it after 10 minutes; the first button press names the question's message when Telegram's answer to the send was lost. A worker lists the folder buttons (`store.RecentFolders`, only folders that exist) and hands them to the core before it shows them. A typed folder is taken before routing: a reply to the question, or the newest question in the same chat and topic; in a linked topic only a path that starts with `~`, or the absolute path of an existing folder. The start runs in a worker, one at a time: `rex.Sessions`, then `NewWindow` into the session named `Rex.NewSession` (case and outer spaces ignored), or `NewSession`, with the tab named `<folder> · <agent>`; then it polls `registry.Agents` every `Timing.NewAgentPoll` until the new block has a session and the core opens its topic (flow 6), or `rex.Process` shows that the program exited, or `Timing.NewAgentWait` passed. While it waits, it reads the screen: a list of answers with a cursor, seen on two reads in a row, is posted as a startup question with buttons `nw:<token>:o:<question>:<answer>`, which the core passes to the waiting worker. That worker presses Up or Down until the cursor is on the answer (reading the screen after each key, `Timing.VimPoll` × 15 at most), then Enter, with `registry.Detect`, the PID that displayed the question, and the pause flag checked before each key (`startup.go`). An open question keeps the wait going, up to 10 minutes. Tab names: after a topic rename succeeds (`rename`, live topics only), `syncTab` looks up the pane's Rex session; when its name is `Rex.NewSession`, it finds the pane's tab (`rex.Blocks` → `WindowID`) and calls `RenameWindow` with the topic name. A failure is logged; the next topic rename tries again.
10. **Phase 6**: photos and documents up to `InputSettings.MaxUploadMB` (default 20) are downloaded to `UploadDir()/<thread id>/` and their path (plus the caption) is delivered like text. Voice and audio notes are transcribed locally when `Voice.EnableSTT` and `Voice.AutoProcessSTT` are on and `Voice.DisableSTT` is not set for an installed Hex CLI. rex-tg downloads the original audio, converts it with FFmpeg to mono 16 kHz PCM WAV (capped at 128 MiB), then runs `hex transcribe <file> [--language <code>]` with Hex's selected model. If Hex or FFmpeg is missing, it offers Yes/No/action items; only Yes installs missing software (Hex and FFmpeg) with Homebrew and prepares the model. When Hex is running, setup waits for its status to show a ready model before confirming; then the owner sends a new voice note. Oversized converted audio gets a shorter-clip notice. Successful transcripts are answered with "🎤 <text>" and queued like text. A durable work marker lets startup report an interrupted transcription once and ask the owner to resend; it never retypes it automatically. Stickers and others answer "Only text is supported for now."; `/pause` stops all typing (KV `paused`) until `/unpause`; `/mute` and `/unmute` set `thread.muted`.
11. **Control panel** [8.9a]: `/rt` sends a `web_app` button to the one `control` page (`livePage(KindControl, 0, "main", …)`). `serveMiniApp` adds `WithControl(newControlPanel(d), d.home)` (`controlpanel.go`). `State` reads `registry.Agents`, the store, and Rex's session names (cached 20 s); the Mac flags come from the core through `evLater`. `Do` runs `start` on the core: it claims kv `cp_act:<act>` (`<unix>|<result JSON>`, a running placeholder first), then runs the action. `unlink` and `new` run on the core; `open` (through `openTopic`, which validates a saved topic and makes a replacement if Telegram deleted it), `rename` (`planRename` on the core, then `runRename` in a worker: `rex.RenameBlock`, a scan, the tab, `evRename`; shared with `/rename`, `rename.go`) `page` (`screenPage`, `filesPage`, `changesPage` in `livepages.go`, shared with `/screen`, `/files`, `/changes`), `new` (`launchWith`, which reports `rex.Started` right after `startTab`, once on every path; `launch` wraps it for `/new`; until it reports, the request is pending), and `forget_folder`/`forget_folders` (`folderChoices`, shared with `/new`'s `newFolders`; `store.RecentFolderUses`, whose `Started` is the newest session's first sight; kv `folder_hidden:<path>`, in ms) finish in a worker, which stores the final result. `clean_topics` runs on the core. The Rex names of `State` come from `rexNames` (one cache, 20 s). Waits: `Timing.ControlCoreWait` for the core, `Timing.ControlOpenWait` for `open`, `Timing.ControlRunWait` for a worker; after them the result is `Pending`. A running placeholder that no run of this process holds (the set `live`) answers that the outcome is unknown. For page-bound notes and template messages, an unknown response stays pending so the page keeps using the same act instead of starting a duplicate. Housekeeping drops claims older than a day (`pruneActRecords`).

### cmd/rex-tg

The authoritative [CLI command and flag inventory](architecture.md#mac-cli-commands) tracks `cmd/rex-tg/env.go` and each subcommand parser. The config path defaults to `~/.config/rex-tg/config.toml`; `--config` belongs to the subcommands that expose it, not the root command.

- `hook`: never prints and always exits 0. Reads at most 1 MiB of stdin, takes `REX_SESSION` and `REX_BLOCK` from the environment, does nothing when `REX_BLOCK` is empty, and writes the spool file described above.
- `login`: reads the token (from the terminal with echo off, or stdin with `--token-stdin`), checks it with `getMe`, stores it with `keychain.Set`, then runs `pair`.
- `pair`: opens the store, calls `daemon.NewPairingCode`, and prints "Send /start <code> to @<bot> within 10 minutes." The running daemon handles the code.
- `unpair`: asks for confirmation unless `--yes`, calls `daemon.Unpair`, then kickstarts the launchd daemon and only reports success once the old daemon pid is gone from `launchctl print` (bounded poll), so no worker holding the old owner in memory can type after success. With a custom `--config` it warns instead of restarting the default job.
- `daemon`: logs JSON to `LogDir()/rex-tg.log` through lumberjack (10 MB, 3 backups), plus stderr with `--log-stderr`; reads the token with `keychain.Get`; stops cleanly on SIGINT and SIGTERM.
- `doctor` checks and prints one line each: the Rex CLI path and `whoami`, the token, `getMe` with `has_topics_enabled`, the pairing, the hooks and files from `install.Inspect`, the launchd agent, the database, the folder modes, and whether a daemon holds the lock.
- `new`: takes one agent key and uses the current working folder. It finds the Rex session by its configured name or remembered ID, then adds a tab; if missing, it creates that session. `cux` uses the installed `cux` command. Arguments after the agent name are appended unchanged to the configured launch command. A file lock in the state folder serializes it with `/new`, so simultaneous first launches share a session. The daemon discovers the new agent from its hook; `/agents` opens its Telegram topic.
- `status` opens the store read-only and prints live/offline/closed counts, queued and unknown messages, and open alerts. Closed-topic details are hidden by default; `status --all` shows them.

### Images in answers

`telegram.(*Client).SendPhoto(ctx, chatID, threadID int64, filename string, data []byte, caption string, silent bool) (Message, error)` uploads with multipart field `photo`, like `SendDocument` (both share one upload helper), and notes the message number. `tgtest` has `sendPhoto` (a message with `Photo` set and a caption, counted like any send).

Schema version 4 rebuilds `outbox_part` so that `format` also allows `image`. It keeps all columns (including `floor_id` and `checked`), all rows, and the index `outbox_part_state`.

`daemon/images.go`: `findImages(markdown, home, cwd) []string` returns the existing image files that an answer names (absolute, no repeats, at most 10, 1 byte to 50 MB). In `work`, a `turn.Post` of kind `answer` also makes an outbox item of kind `image` (key `<answer key>:images`, silent, one `image` part per file, `Content` the path, `Filename` the base name) when `Display.SendImages` is on. It goes into the same `CommitBatch` as the answer.

`sender/image.go`: `sendImage` reads the file at send time. A missing, unreadable, or over 50 MB file fails the part with a short reason. A PNG or JPEG of at most 10 MB whose `image.DecodeConfig` gives width plus height of at most 10000 and a side ratio of at most 20 goes out with `SendPhoto`; all others with `SendDocument`. The caption is the file name. A 400 error on the photo falls back to `SendDocument` in the same attempt. Other outcomes use `judge` and `finishPart` as for any part.

### Legacy rich outbox parts

`telegram.(*Client).SendRichMessage(ctx, chatID, threadID int64, markdown string, silent bool, markup *InlineKeyboardMarkup) (Message, error)` sends `{"chat_id", "message_thread_id", "rich_message": {"markdown": …}, "disable_notification", "reply_markup"}`. Schema version 2 added `rich` to `outbox_part.format`. The sender still handles `rich` parts already queued by older versions. New Markdown does not create these parts: all new Markdown uses the shared Telegram HTML renderer, and the legacy `[display] rich_messages` setting is ignored. On a 400 error (`ClassParseEntities` or `ClassBadRequest`), an older rich part falls back through `sendText` as HTML (plain text when Telegram cannot parse that), or as a `.md` document when the text is longer than 4000 characters. A 429 does not change the format: the part waits like any other part (`pauseFor`, design 9.3).
