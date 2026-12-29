# rex-tg reference

New here? Follow the [quick start](quickstart.md) to install and send a test prompt. This guide covers setup options, daily use, and service operations. For every CLI command, Telegram command, and button, see the [command catalog](architecture.md#feature-and-command-catalog). [Back to README](../README.md).

## On this page

[Setup](#setup-details) · [Using rex-tg](#using-rex-tg) · [All settings](#configuration) · [Mini App](#mini-app) · [Voice](#voice-notes) · [Run, stop, and update](#run-stop-and-update) · [Logs](#logs) · [Uninstall](#uninstall) · [Troubleshooting](#troubleshooting) · [Privacy](#privacy)

## Setup details

### Install with Homebrew

```sh
brew tap arrokh/rex-tg https://github.com/arrokh/rex-tg
# If Homebrew requires trust for the tap's formula:
# brew trust --formula arrokh/rex-tg/rex-tg
brew install arrokh/rex-tg/rex-tg           # released version pinned by the formula
# Or build the latest main instead:
# brew install --HEAD arrokh/rex-tg/rex-tg
```

Homebrew builds from source, so it needs Go (it installs it as a build tool).

Homebrew clones the pinned Git tag from the public repository. No GitHub token is needed to install from this tap.

`rex-tg install` writes the stable path `<prefix>/opt/rex-tg/bin/rex-tg`, not the versioned Cellar path. That path stays valid after an upgrade.

For upgrades, see [Run, stop, and update](#run-stop-and-update). Add `--fetch-HEAD` to `brew upgrade` if you installed HEAD.

If you installed with `make install` before, move to the brew binary in two steps:

1. Run `"$(brew --prefix)/bin/rex-tg" install`. The hooks, pi extension, and launchd then name the brew binary; the skills are installed alongside them.
2. Replace the old copy with a link: `ln -sf "$(brew --prefix)/opt/rex-tg/bin/rex-tg" ~/.local/bin/rex-tg`. Do not just delete it: agents that run already read their hook settings when they started, and keep calling the old path until they restart.

`rex-tg doctor` warns while a second copy is left.

To remove: run `rex-tg uninstall` first, then `brew uninstall rex-tg`.

### Build from source

Install [mise](https://mise.jdx.dev/) and make, then run:

```sh
git clone https://github.com/arrokh/rex-tg.git
cd rex-tg
mise install
mise exec -- make install
```

This builds `main` and places the binary in `~/.local/bin`. Add that directory to `PATH` if needed. This step does not install integrations or start the daemon. Continue with [Create your bot](quickstart.md#3-create-your-bot) in the quick start. Do not run `make install` over a symlink that points to a Homebrew binary.

### Token and pairing code (`rex-tg login`)

1. macOS `security` asks for the token. Paste it. It is not shown.
2. rex-tg checks the token with Telegram, and stores it in the Keychain.
3. It tells you if Threaded Mode is off.
4. It prints a pairing code. The code works for 10 minutes.

`rex-tg login --token-stdin` reads the token from one line of standard input. Use it in scripts.

If the shell cannot find `rex-tg`, add `~/.local/bin` to your `PATH`. The hooks and the launchd job use the full path, so they do not need `PATH`.

### Agent integrations, skills, and daemon (`rex-tg install`)

The command changes these files:

- **Claude Code:** adds six hook entries to `~/.claude/settings.json`: `SessionStart`, `UserPromptSubmit`, `Stop`, `PermissionRequest`, `Notification`, and `SessionEnd`.
- **Codex:** adds four hook entries to the end of each event list in `~/.codex/hooks.json`: `SessionStart`, `UserPromptSubmit`, `Stop`, and `PermissionRequest`.
- **pi:** writes the extension `~/.pi/agent/extensions/rex-tg.ts`. It reports session changes, `agent_start`, and `agent_settled`. After upgrading, run `rex-tg install --only pi` and reload the extension in existing Pi sessions.
- **Claude Code:** installs the personal skill `~/.claude/skills/rex-tg/SKILL.md`.
- **Codex and Pi:** install one shared skill at `~/.agents/skills/rex-tg/SKILL.md`.
- **launchd:** writes `~/Library/LaunchAgents/local.rex-tg.plist` and starts the daemon. launchd starts it at login and restarts it on failure.

Before it changes `settings.json` or `hooks.json`, rex-tg saves a backup next to the file. It keeps the 5 newest backups. Skill files are marked as rex-tg-owned; replacing one or removing it saves a backup too. If a skill file already exists at an install path and is not marked as rex-tg's, install leaves it alone and reports a conflict. Move that file before running install again.

`--only claude` installs Claude Code's hooks and skill. `--only codex` or `--only pi` installs that agent's integration and the shared Codex/Pi skill. The shared skill stays installed while either Codex hooks or the Pi extension remains. The launchd job is still installed.

After the install, restart agent sessions so they discover the skill and integration. Start Codex once and trust the new hook entries.

### Pairing (`/start <code>`)

Send the code after `rex-tg install`. The daemon reads the code only while it runs.

- The first valid code makes your account the owner.
- The bot answers no one until pairing is done.
- A code works once, for 10 minutes. Run `rex-tg pair` for a new code.
- After 5 wrong codes from one Telegram account, that account cannot pair with this code. After 200 wrong attempts across all accounts, pairing locks for everyone. Run `rex-tg pair` to create a new code and clear both counts.

### Unpairing (`rex-tg unpair`)

If the paired Telegram account is lost, changed, or compromised, run `rex-tg unpair` on the Mac. It asks you to type `unpair` to confirm (`--yes` skips the question). It revokes the owner, forgets the learned Mini App logins, and makes a new keyboard-button key, so the old account and its buttons stop working. It restarts the launchd daemon, which keeps the old owner in memory until it restarts, and reports success only once the old daemon process has actually exited and no foreground daemon still holds the instance lock. If it cannot confirm that (for example, the daemon runs in the foreground), it warns that the revocation is not yet in effect and exits non-zero; restart the daemon yourself, then pair again. Queued and in-flight input and legacy scheduled messages from the old account do not deliver after unpairing, not even if the same account pairs again once secured; a paste already dispatched to Rex in the moment before unpair may still land, since unpair cannot recall an operation Rex has already received. Later keyboard notes go only to the paired owner's topics, so the old account never receives buttons carrying the new key. Queued rex-tg messages for the old account are cancelled. Agent answers and status notices keep arriving until those topics close. A message that was already being sent may still arrive. Saved automations are kept: enabled ones resume if the same account pairs again, and a different account does not inherit them. An automation run that finishes while its owner is unpaired still saves its result, but queues no notice. Then run `rex-tg pair` to pair a new account. The command runs only on the Mac, so it cannot be triggered from Telegram.

### Doctor (`rex-tg doctor`)

Doctor checks:

- the Rex CLI, and `rex whoami`
- the bot token, `getMe`, and Threaded Mode
- the database, and whether an owner is paired
- the Claude Code and Codex hooks, the pi extension, and both skills
- the launchd job, and the folder modes
- whether a daemon is running
- the Mini App, when `[miniapp] url` is set: safe settings (`listen` on `127.0.0.1` with `tailnet_only`), that `tailscale serve` sends the address to rex-tg with Funnel off, and that the page answers. It only reads Tailscale's setup.

## Using rex-tg

### Start from a terminal

In a project folder, run `rex-tg new pi`, `rex-tg new claude`, `rex-tg new codex`, or `rex-tg new cux`. The command starts the agent in the current folder, in a tab under `[rex] new_session` (default `rex-tg`). `cux` must be installed. Arguments after the agent name are passed to it unchanged; for example, `rex-tg new cux --resume <session>` passes `--resume <session>` to cux. When the daemon is running, a fresh `rex-tg new` session requests a topic by default. Use `/agents` to open one manually if needed. `rex-tg new --config FILE <agent> [agent args...]` uses another config file. If Rex does not confirm that it made the tab, check the session before running the command again; Rex may have started it anyway.

### Commands in a topic

See the [active Telegram command catalog](architecture.md#telegram-commands) for the full list, including commands not shown in Telegram's slash menu. In a linked topic, unrecognized slash commands go to the agent. Use `//name` to send `/name` directly to the agent when the bot would otherwise handle it. Agent commands wait until the agent is idle; 👍 confirms typing, not successful execution.

Common commands and settings:

| Command | What it does |
| --- | --- |
| `/info` | Shows the session, the pane, the state, and the settings. |
| `/last` | Posts the newest answer held from the Mac in this topic, once. It also moves the focus to Telegram: later chats typed on the Mac in this session, prompts and replies, come here too, even when no answer was held. This lasts until the agent starts another session, or until `/last off`. |
| `/last off` | Stops that. The next chat typed on the Mac is held again. |
| `/bookmark`, `/b` | Save the message you are replying to. To save a full agent answer, use its Annotate page. |
| `/bookmarks` | Open the global Bookmarks page in the Mini App. |
| `/screen [lines]`, `/screen text [lines]` | Sends the pane's screen as a picture, or as text. See [`/screen`](#screen). |
| `/files`, `/changes` | Opens the read-only file browser or available git comparisons in the Mini App. |
| `/approve`, `/deny` | Selects a recognized answer to an open permission prompt. |
| `/esc`, `/interrupt`, `/key <keys>` | Presses Escape, stops the turn, or presses keys. |
| `/force <text>` | Bypasses readiness and prompt waiting; owner, live-target, process, and pause checks remain. |
| `/model [name]`, `/effort [level]` | Shows or changes the model and the thinking effort. See [`/model` and `/effort`](#model-and-effort). |
| `/mode progress\|block\|final` | Sets how replies appear. |
| `/verbose on\|full\|off` | Shows each tool call (`on`), and also its output (`full`). |
| `/reasoning on\|off` | Shows the agent's thinking, when the agent stores it. |
| `/resend [id]` | Sends again a reply that may not have arrived. |
| `/mute`, `/unmute` | Answers arrive without or with sound. |
| `/at <time or delay> <text>`, `/at`, `/at cancel <n>` | New schedule creation is retired; `/at` lists legacy schedules and `/at cancel <n>` removes one. See [`/at`](#at). |
| `/rename`, `/rename <name>`, `/rename auto` | Renames the topic, the agent's session, its Rex pane, and its Rex tab. Without a name, rex-tg makes a short one from the conversation, such as `fix-login-token`. `/rename auto` names the topic after the session again. |
| `/recreate` | Restarts an idle, managed Pi, Claude Code, cux, or Codex session in a new tab. It resumes the exact session and keeps the same topic and history. See [Recreate](#recreate). |
| `/unlink` | Stops mirroring. The Telegram topic and its messages stay as history. |
| `/destroy confirm` | Permanently deletes the linked Telegram topic and its messages. The bot needs permission to delete topics. The Rex pane stays open. |
| `/attach` | Lists resolved Rex agents with no open topic. Each choice shows its Rex pane name and has a read-only `👁 Peek` before you attach it to this existing Telegram topic. A live topic must be unlinked first. |
| `/annotate` | Says that ✍️ Annotate opens from its button under the message box. |
| `/rekey` | Makes a new key for the buttons under the message box; the old buttons stop working. |
| `/help` | Lists the commands and brings the buttons back. |

### Recreate

Start Pi with `/new pi`. Older and externally started panes are refused because rex-tg cannot prove they stay open after exit. cux and Codex are not supported.

Claude Code requires an explicit opt-in. Install current Claude hooks with `rex-tg install --only claude`, then set the following in the config and restart the daemon. Use your actual absolute paths and a trusted native Claude executable, not a script or wrapper.

```toml
[agents.claude]
launch = ["managed-direct", "/Users/you/.claude", "/Users/you/.local/bin/claude"]
```

Start a **new** pane with Telegram `/new claude`. This mode uses local Rex with `--shell=none` and pins `CLAUDE_CONFIG_DIR` to the hook-installed `~/.claude` directory. It does not inherit account or provider environment variables from Rex or the shell. `/recreate` refuses default-shell and existing unproven panes, a changed launcher or profile, and transcripts outside the pinned project's Claude directory. Ordinary `launch = ["claude"]` is unchanged. The `rex-tg new` CLI does not start `managed-direct` panes.

To opt in for cux, configure both native executables. This mode supports native cux 0.4.1, not the npm shim. Use the hook-installed Claude directory. Set `cux config set auto_resume false` and `cux config set auto_message ''` before launching a new pane with Telegram `/new cux`. Managed launch checks those settings in `~/.config/cux/config.json`; it does not change them. This prevents cux from replaying a prompt or adding a continuation message. cux still selects its account normally. Resume uses the same Claude UUID through cux, never plain Claude as a fallback. Without this setting, ordinary `/new cux` works as before but cannot be recreated.

```toml
[agents]
cux_launch = ["managed-cux", "/Users/you/.claude", "/Users/you/.local/bin/cux", "/Users/you/.local/bin/claude"]
```

Codex also has an explicit managed launch mode. It requires a separate, canonical CODEX_HOME directory and a trusted native Codex executable. Its `hooks.json` must already contain current rex-tg hooks; the current install command targets `~/.codex`, so preparing hooks in a different CODEX_HOME is an out-of-band step. The managed launcher uses local Rex with `--shell=none`, verifies the exact profile hooks and pins the native executable, and passes only an allowlisted environment with `CODEX_HOME` set to that directory. It starts Codex with `--no-daemon` so the private process does not use the shared background server. It does not inherit Codex/provider credential variables. Codex `/recreate` verifies the exact native session with a fresh `/status` card, without starting a model turn. Ordinary `launch = ["codex"]` remains unchanged.

```toml
[agents.codex]
launch = ["managed-direct", "/Users/you/.config/rex-tg/codex-profile", "/absolute/path/to/native/codex"]
```

Start a **new** pane with Telegram `/new codex`. The configured profile cannot be the default `~/.codex`, and both the profile and executable must resolve to canonical paths. `rex-tg doctor` checks the selected profile and executable. The `rex-tg new` CLI does not start `managed-direct` panes.

Run `/recreate` in the agent's topic when its input is empty and idle. The bot refuses open prompts, queued messages, unknown screens, stale processes, and deleted or unverified topics. An uncertain exit or launch is never repeated. Inspect the original pane, the new tab if present, and `/agents` before acting. If a Claude Code `/exit` paste may still be in the original editor, rex-tg holds Telegram input and keys for that pane, even after a daemon restart. Clear the draft in Rex and leave the editor empty to allow pending input to continue.

### Buttons under the message box

rex-tg adds a keyboard under the message box: 🎛 Panel, 🖥 Screen, 📁 Project, ✍️ Annotate, 🔖 Bookmarks, and 🧩 Templates. Telegram shows it in place of your normal keyboard; tap ⊞ in the message box to switch between the two. Config is a tab inside Project, not a separate keyboard action.

- With the Mini App on, the page buttons open at once: the control panel, live screen, Project, [Annotate](#annotate), global [Bookmarks](#bookmarks), or [Templates](#templates). Project groups Files, Git changes, and Config; `/files` and `/changes` still open their individual views. Config applies only to the session in the linked topic where you open it.
- Telegram gives a page that a keyboard button opens no signed login data. So each button's address carries a key that rex-tg made (64 random characters, kept in rex-tg's store). The key opens pages and authorizes validated actions in the control panel, including rename, unlink, and starting an agent; you do not need to open `/rt` first. Annotate sends also use the key, but only from the page's bound topic/session and with your verified Tailscale login. Actions are checked and claimed once. The key cannot pause or unpause typing. A signed panel opened with Telegram init data still needs data from the last hour to act. A page opened with an old key says "This button is old"; `/rekey` revokes the old key.
- `/rekey` makes a new key at once. The old buttons stop working, and the main chat and every open topic get new buttons in a short silent note. Use it when a button's address may have leaked.
- Without the Mini App, the buttons send their labels as text. Config is not a separate keyboard action; use the Config tab inside Project when the Mini App is on, or `/model` and `/effort` in a linked topic. The other buttons act like `/rt`, `/screen`, `/annotate`, `/bookmarks`, or `/templates`. Saving a full answer from Annotate needs the Mini App. A button never goes to the agent as a prompt.
- Only a new message can carry the keyboard. rex-tg sends it with the pairing answer, with the first message of each new topic, and with every `/help` answer.
- On the first start after an update that changes the buttons, after a change of `[miniapp] url`, and after `/rekey`, rex-tg posts one short silent note to the main chat and to every open topic. The note carries the keyboard, so a topic that existed before shows the new buttons without `/help`. A closed topic gets no note. Each topic gets each note at most once, also after a restart.
- It is not yet known whether each Telegram app keeps one keyboard for the whole chat or one per topic. So every open topic gets its own note, with its own topic in the buttons' addresses. If a button opens the wrong topic, send `/help` in the topic you are in.

### Templates

🧩 Templates stores up to 50 named messages in the rex-tg database on the Mac. They sync across devices that can open this Mini App. Use the up and down controls to reorder shared templates; the order is saved with them. New templates appear first. Existing templates saved on a device are imported when you next open Templates; a shared copy is never overwritten by an older local copy. Create, edit, or delete a template; sending uses its exact message text, not its name. Select several templates to send their text as one message, separated by blank lines in the order you checked them. **Uncheck all** clears the selection; the combined message can be at most 16,000 bytes. Saving needs fresh signed Telegram data, or a keyboard launch with your verified Tailscale login. Sending is tied to the topic and agent session shown by the page, uses the normal queued-message checks, waits until the agent is ready, and follows `/pause`. The topic gets a copy after rex-tg queues the message. Keyboard launches require your verified Tailscale login; signed launches require fresh Telegram data. An uncertain send keeps the same action ID for retry, so a retry does not queue the message twice. If the result stays unknown, check the topic before confirming a new send. A confirmed send closes the Mini App.

### Bookmarks

Save any message by replying to it with `/bookmark` or `/b`, in the main chat or a topic. To save a complete agent answer, open ✍️ Annotate and tap the bookmark button in the upper-right corner of its card. This saves the full redacted answer, not only one part. The button shows when the answer is already saved. Saving the same message again does not make another entry. New answer messages no longer have Bookmark buttons. Telegram does not let rex-tg enumerate old chat messages, so older messages may still show their old button until it is used; that legacy action removes its controls after the tap. Telegram only sends `message_reaction` updates to bot administrators; rex-tg's private owner chat cannot use reactions as the automatic trigger.

🔖 Bookmarks is global, not tied to the topic that opened it. The page shows saved messages newest first, filters by source topic (including Main chat), and opens each snapshot in full detail. A saved answer uses its complete redacted Markdown while its outbox row is retained. Other messages keep their text or caption; links in Telegram text and captions keep their target and render like Whole answer, and list previews include the target. For media without a caption, the page shows a label, not a downloaded copy of the media. Plain-text bookmarks link only HTTP and HTTPS URLs. From detail, choose **Delete bookmark** and confirm to remove the saved copy; the original Telegram message is not deleted. Removal is shared across devices. It uses fresh signed Telegram data, a verified owner Tailscale login for a keyboard launch, or the verified owner Tailscale login in external-browser mode, and can be safely repeated. If another device already removed the bookmark, its detail is not shown; Bookmarks returns to the refreshed list with the selected topic filter and reading position kept. Each bookmark stores its source topic ID and name with the message snapshot, independently of the topic, agent session, inbound history, and ordinary 30-day cleanup. It remains in Bookmarks after a topic is unlinked, closed, or deleted, until you remove the saved copy. When your owner Tailscale login is known or listed in `tailnet_users`, **Open in browser** opens the same Bookmarks page in an external browser. This route requires Tailscale Serve and never puts the Mini App key or Telegram data in the URL.

### Annotate

✍️ Annotate opens the answers of the agent's current session in the topic, newest first. It reads them from the agent's own transcript, so an answer shows whether or not it went to Telegram, such as one held while you worked on the Mac. Scroll down for older ones; they load ten at a time. If the transcript is gone, only the answers sent to Telegram show. Answers from other topics, and from the topic's earlier sessions, never show. The page's title names the topic and the session, unless it repeats the opening words of the first answer. Saving a note keeps your reading position.

- Each answer card has a bookmark button in its upper-right corner. Tap it to save the full answer, also one that never went to Telegram; the button then shows its saved state. Saving needs fresh signed Telegram data, or the verified owner Tailscale login for a keyboard launch.
- When answers load, Annotate focuses the first answer block if no other control has focus. If a sheet is open while they load, it focuses the first block after you close the sheet.
- On a hardware keyboard, use `J` for the next annotation target and `K` for the previous one. If no answer block is focused, `J` starts at the first block and `K` starts at the last. The bottom bar shows this hint even before you add a note. `Enter` or `Space` opens the focused block's note editor. `Shift+⌘+Enter` (or `Ctrl+Shift+Enter`) opens Review. These shortcuts do not fire in text fields or while a sheet is open.
- Tap a paragraph, a list item, a heading, a table row, or a line of code to add a note to it. Or select part of the text and tap `✍️ Note on selection`. Notes are marked with numbers; tap one to change or delete it.
- Each point of a list is its own line, also when the agent wrote the points without line breaks (`1. build 2. test`).
- To put one note on several lines, tap a line, then **Select more lines**, tap the other lines, and tap **Add note**. The lines must be in the same answer. With a mouse, Shift+click picks lines, and Shift+click again takes all lines in between. On a keyboard, `Shift+Enter` starts picking, `Space` adds or removes a line, `Enter` opens the note, and `Esc` cancels.
- The note editor has quick actions for `Yes` and `No`; either one saves the note and closes the editor in one tap. The existing-comment button restores the saved comment on this note, or reuses the latest saved comment when adding a new one; it fills the editor, so tap `Save` to keep it. Annotations are green for Yes, red for No, and purple for comments. Use `Review` to send.
- If Telegram on iPad does not pass the keyboard to Annotate, use **Open in browser** and open the page in Safari itself. The first batch of answers is in the initial page, so the browser can focus the first block immediately. This needs Tailscale Serve and a verified owner login. Notes stay in that browser and can be copied; send and bookmark actions stay in Telegram.
- Add Note and Review focus their text fields when opened. On a hardware keyboard, ⌘/Ctrl+Enter saves and closes Add Note, ⌘/Ctrl+Y saves Yes, and ⌘/Ctrl+N saves No. In Review, ⌘/Ctrl+Enter sends to the agent and ⌘/Ctrl+Y copies the notes.
- `Review` lists the notes. You can add a message to the agent. Then choose how to send:
  - `Send to agent`: rex-tg sends the notes to the agent as one queued message. It waits until the agent is idle and follows `/pause`; the topic gets a copy (`✍️ Notes sent to the agent`). Keyboard launches require your verified Tailscale login; signed launches require fresh Telegram data. The action stays on the page's topic and session. If the agent started a new session meanwhile, or the page belongs to another topic, the notes are refused. After a successful send, the notes disappear from this page and the Mini App closes. An uncertain send keeps the notes and action ID, and leaves the Mini App open; retries use the same ID. After ten minutes, the page asks you to check the topic before starting another send.
  - `Copy`: copies the notes. Paste them in the topic yourself.
  - `Put in message box (beta)`: opens the bot's chat with the notes in the message box. Telegram may open the main chat instead of the topic.
- The message quotes each part you noted, with your note under it.
- `📄 Whole answer` pages work the same way: tap or select parts of the long answer, add notes, and send them. There, `Send to agent` goes straight from the page, signed by Telegram (open the page again after an hour). It sends once, also if you tap twice. A whole answer from before this version does not know its topic; use `Copy` there.
- Notes that you have not sent stay on the phone, also when you close the page. Once sent, they are removed from this page, the Mini App closes, and no restore copy is kept. If the result is uncertain, rex-tg keeps the notes and same action ID. After ten minutes, it asks you to check the topic before starting another send.

### Agents and topics

- Starting an agent directly in Rex does not create a topic. Use `Open` in `/agents` or attach it in the Mini App. Only `rex-tg new` requests automatic opening for a fresh terminal session. Sessions already running when rex-tg starts, and other existing unlinked sessions, keep the manual `Open` flow.
- `/agents` lists the agents: the ones that wait for you first, then working, then idle, each with how long it has been in that state, such as `waiting for you · 12m`. The Rex line in /agents and the Mini App shows the tab name and pane number. For unnamed tabs it uses the terminal title, then a useful pane label. The list shows cached names while Rex refreshes them in the background. A cold cache can show a pane label first. Tab metadata refreshes on demand after 20 seconds and titles after 30 seconds. Temporary failures retain known labels for at most 90 seconds. Routine working/idle changes settle for 12 seconds. Continuous changes can defer a redraw for at most 30 seconds. Telegram limits still apply. `💻 on the Mac` marks a session in use on the Mac.
- From inside an agent session, ask for its topic with `/rex-tg attach` in Claude Code, `$rex-tg attach` in Codex, or `/skill:rex-tg attach` in Pi. The skill runs `rex-tg attach` in that pane. If the session has a topic, the agent tells you its name and link, and nothing changes. If it has none, rex-tg creates the topic and links it. A topic that you deleted in Telegram is not replaced. The daemon must be running. After an update, run `rex-tg install` and restart the agent sessions, so they read the new skill.
- Tap `👁 Peek` to read the latest conversation messages. Peek uses the agent's structured transcript, hides reasoning and tool output, and does not create a topic or change message delivery. `Open` keeps its existing behavior. The newest `/agents` list updates when an agent or its buttons change. Elapsed times are snapshots. Tap `↻ Refresh` to update them without waiting for a state change. If Telegram rejects an automatic edit, rex-tg stops retrying the same content after a permanent refusal or six failed attempts. You can still refresh manually. Pin it to see all agents at a glance. Older lists do not change.
- Tap an agent's `Open` button: rex-tg checks an existing topic before giving you a link. Idle topics are not polled, so a deleted topic can stay listed until you open it or a send or rename reports it missing. If Telegram reports the topic deleted, rex-tg confirms that independently, detaches the local link, and does not make a replacement topic. The Rex pane stays open: Rex's `rex block close --help` has no atomic guard for the expected pane occupant, so closing it is a compatibility blocker. `TOPIC_CLOSED`, invalid IDs, and uncertain results do not authorize a pane close.
- In an unlinked, offline, or locally closed Telegram topic, `/attach` lists resolved Rex sessions that have no open topic. Each row shows its Rex pane name and ID. Tap `👁 Peek` to inspect its latest conversation without linking it; tap `Attach` to link that exact pane and session to this same Telegram topic. rex-tg posts a link card and backfills recent answers. It does not create a new Telegram topic or type into the agent. A live topic must be unlinked first. An agent already serving another open topic is not offered. A stale attach button is rejected if its pane now runs another session. A closed topic's unsent old-session output is discarded; if a message is already in flight, wait for it to finish and try again. The link card carries the reply keyboard, and the topic uses the configured `[display] mode`.
- An agent marked `(guess)` has no hook report yet. rex-tg took the newest transcript in the agent's folder that changed after the agent started.
- An agent marked `(waiting for session)` has no known session file yet. rex-tg learns it at the agent's next prompt or turn end.
- A topic is named after the name you gave its Rex tab (see below), else its Rex pane when you named the pane, else the agent's session name. The name follows changes of all three.
- `/rename <name>` in a topic renames three things: the topic, the agent's Rex pane (`rex block rename`), and its Rex tab. A tab that also holds another agent's pane keeps its name. The tab of an agent that `/new` started follows the topic's name, with ` #2` when another tab of that session has the name. The reply says what was renamed, and what was not and why. `/rename` always sends the name to Telegram, even when rex-tg thinks the topic has it, and the reply says what Telegram answered (renamed, already had that name, refused, or no answer). So sending `/rename` again fixes a topic whose name did not change. In this private chat, Telegram keeps a new topic name but sends the Telegram apps no notice of it (a Telegram bug, [tdlib/telegram-bot-api#915](https://github.com/tdlib/telegram-bot-api/issues/915)). So an app that already shows the topic may keep the old name until it loads its topics again, and Telegram for Android keeps it until its local data is cleared. The reply says so; no bot call fixes it. The name sticks; `/rename auto` names the topic after the agent's session again (so a topic cannot be named "auto"): the pane gets Rex's default name `shell` back, and the tab takes the topic's new name. Both forms replace a pane or tab name that you set yourself in Rex. `//rename` sends `/rename` to the agent, such as Claude Code's own command. An agent cannot rename its topic: asked to, it may rename its Rex session instead, and rex-tg names the session for `/new` back to `rex-tg`.
- `/rename <name>` also names the agent's own session: rex-tg types `/rename <name>` in Claude Code and Codex, and `/name <name>` in Pi. The command waits until the agent is idle. It is skipped when typing is paused or the agent's input shows text that you typed. After this, `/rename auto` keeps that name, because the session has it.
- `/rename` without a name makes a name from the conversation: 2 to 4 lowercase words joined by hyphens, at most 32 characters. Claude Code makes it with its own `/rename`. For Codex and Pi, rex-tg makes one separate call to the same agent program (`codex exec` or `pi --print`), without tools and without a saved session. It sends up to 10 of the latest messages, shortened and with secrets removed, to that agent's model provider, and it uses some of your quota. The agent must be idle, with an empty input and no waiting messages. When no name can be made, the old name stays and the bot says why.
- A name starts with a letter or digit, because Telegram draws a topic's icon from its first character. Legacy stopped-topic names (🔴) get the same cleanup. pi's `[folder][kind]` tags before a session name go: the folder tag is dropped, and other tags move to the end. Markdown marks (`**`, `` ` ``) and leading symbols go too.
- A new session in the same pane, such as after the agent's `/clear`, takes over the topic. The bot posts a divider, such as `── claude · new session (clear) ──`.
- After a Rex restart, the topic follows the session when the agent resumes in its pane, if the topic is still open.
- When an agent exits or its pane closes, rex-tg posts `🔴 agent stopped`, finishes any running turn and in-flight paste, then tries to close the Telegram topic after queued answers and notices. The topic and its history stay in Telegram. rex-tg detaches the local link; it does not stop or close the Rex pane. If the session resumes, `/agents` lists it without a topic. Open it there to create a new topic with recent answers backfilled. A Telegram close error is logged; rex-tg still detaches the ended session. Retryable or uncertain close failures are retried on the next daemon start. A permanent Bad Request is not retried because Telegram will reject the same close again.
- When you open a topic, the bot posts an intro card (session, pane, folder, mode) and the last 3 final answers (`backfill`).

### `/new`

- Tap the agent, then tap a folder or send a path such as `~/work/app`. cux is one of the agents when it is installed.
- The folder buttons, at most 6: the folders in `[rex] new_folders` first, in their order, then the folder of this topic's agent, then the folders where agents ran recently, newest first. A folder that no longer exists is left out, and so is a recent folder that you removed in the control panel ([`/rt`](#rt-control-panel)), until an agent starts a new session there.
- Every tab started by `/new` or `rex-tg new` goes into one Rex session, `rex-tg` (`[rex] new_session`). rex-tg makes the session when it is missing. If an agent in it renames the session, rex-tg tries to name it back at the next 30-second name check, no more than once every 10 minutes.
- When the agent reports its session, rex-tg links its topic and queues the intro card before it posts the “Opened” link. The new topic is ready when you open it.
- A tab is named after its folder and agent, such as `app · pi`. The tab follows its topic name: at link time, and at the 30-second name check when its label differs. When you (or an agent, with `rex window rename`) rename the tab, rex-tg keeps that name, and the topic takes it at the next name check. Rename the tab back to its `<folder> · <agent>` form, such as `app · pi`, and rex-tg names the tab and the topic again. When the topic has only the folder name, the tab keeps the `<folder> · <agent>` form. Two tabs with one name get ` #2`, ` #3`. Tabs in other Rex sessions are never renamed.
- The agent starts as if you typed its name in a terminal, so your `~/.zshrc` applies.
- If the agent asks something before it starts, such as "trust this folder?", the question comes to the chat with a button per answer. A button moves the cursor there and presses Enter. rex-tg checks the screen after each key and verifies that the same agent process still owns the question.
- In a topic, `/new` also starts another agent. `//new` sends `/new` to the agent.

### Waiting and sending

- A message you send while the agent works joins the current run at once, as typing on the Mac does. Claude Code reads it after its current tool. Set `[input] while_busy = "wait"` to wait until the agent is idle instead.
- A message still waits while a prompt is open, or for a moment right after another message was typed. Agent commands (`//compact`, `/model` buttons), shell commands (`!ls`), and the note of a prompt answer normally wait until the agent is idle. After a terminal agent error, confirmed by the newest Rex status owned by the pane's process and current registry readiness, the next queued Telegram message can be sent as recovery input. rex-tg rechecks status before paste and Enter. If the agent is working or blocked before paste, the message stays queued. If it changes after paste, rex-tg withholds Enter and marks delivery uncertain. The pane, process, and prompt-screen checks still apply.
- When you answer a prompt, on the Mac or in Telegram, the waiting messages go in as soon as rex-tg sees the prompt gone. Claude Code and Codex send no signal for an answer, so rex-tg reads the screen: when the agent's transcript goes on, and every 3 seconds while the pane waits (every 15 seconds after the first minute). Key hints such as `Esc to cancel` at the bottom of the screen mean a prompt is still there.
- While the agent works, rex-tg reads the screen right before it types. If a prompt is on the screen, it waits instead of typing into it.
- Send `/queue` in a linked topic if you want to check the queue manually.
- Reactions are hints: 👍 after the transcript confirms the prompt and 👎 on refusal. Ordinary messages have no reaction while typing. Commands that do not appear in the transcript are acknowledged after typing. Telegram's long rate-limit hold also blocks reaction writes, so a reaction may be delayed until the hold ends. rex-tg keeps the newest desired reaction across daemon restarts for up to seven days.
- Messages that wait share one inline notice after the oldest has waited 3 seconds. When a newer chat message is recorded or a queued bot reply arrives, rex-tg moves the notice below it. It says what they wait for and how many wait, such as `⏳ 2 messages wait until the prompt is answered.`, then lists each queued message as a bullet with a 25-character preview (longer previews end with `…`). It has a cancel action. Send is offered only for the eligible messages at the front of the queue. The button says **Send all now** when all are eligible, or shows a smaller send action when only the first messages are eligible. `⚡ Send all now` sends your steerable messages, starting at the front of the queue and stopping at the first agent command, shell command, or prompt note: that one normally waits until the agent is idle (or is sent as recovery input after a terminal error), and so does what you sent after it, so the order stays. The notice goes away when the message is typed or refused (👎).
- Waiting messages go in the order you sent them. Each one is its own turn.
- After a terminal error, rex-tg can send the next queued message as recovery input when the newest Rex status is owned by the pane's process and confirms the error or shows that the agent has settled, while the registry still reports error or readiness. It checks again before paste and Enter, and Rex compares the status once more right before each input. If the agent is still working or blocked before paste, the queue waits. If the status changes after paste, Enter is withheld and delivery is marked uncertain. This does not restore quota, switch profiles, or replay expired messages.
- If a slash command is still waiting after an agent error, check `/queue` and the pane in Rex; it may be waiting on an open prompt or another safety check. Do not enter the command again while queued. Later messages wait behind it. `Cancel all` cancels every waiting message in that topic.
- `⚡ Send now` types waiting text at once. Commands and prompt notes normally wait for idle; after a terminal error, queued input can be sent as recovery input with the usual owned Rex status, registry readiness, pane, process, and prompt checks. All three agents steer: the message joins the current run.
- Telegram splits long messages into parts. rex-tg joins parts that arrive close together into one prompt. The window is 300 ms, or 1500 ms for long messages.
- A reply tells the agent what you reply to. Your text comes first, then `In reply to:` and the replied message as a quote (`> …`), cut at 600 characters. If you quote part of a message in Telegram, only that part is sent. A rich-message answer reaches rex-tg without its text in a reply, so rex-tg quotes the text it sent. A reply to an answer that came as a `.md` file, or to a code file, quotes its start too; a reply to an image quotes nothing.
- This works for replies to the agent's messages (answers, tool lines, prompts typed on the Mac) and to your own messages. A reply to one of rex-tg's own messages (notices, alerts, cards) sends only your text. So do an agent command such as `//compact` and a shell command such as `!ls`.

### `/model` and `/effort`

In a linked topic, open the **Config** tab inside **📁 Project** to change the model and thinking effort of that session. Choose a model and/or thinking level, then tap the single **Save** button to submit the changes together; changing a selection alone does not apply them. After the change is queued, the Mini App closes. Choose a model from a searchable list: Pi reports the session’s scoped models (from `enabledModels` or `--models`), or its available registry when the session has no scope. Codex uses the catalog configured in the linked session’s Codex home, or that home’s model cache if no custom catalog is configured. Claude Code (including CUX) uses an `availableModels` allowlist from managed settings, or the linked profile and project settings when no managed allowlist is set. Allowlist entries match model ID prefixes by default; Managed Settings can set `availableModelsMatch` to `"exact"` to require an exact match. It follows managed `modelPicker` settings, or the linked profile’s `modelPicker`; without a custom picker, it uses Claude’s built-in model choices. A custom `modelPicker` can add to or replace the built-in choices; Config shows model IDs, not custom labels. These local sources do not expose account-only options or launch-time overrides that exist only in the running agent. Config rejects models outside the list. A model list set under `[agents.<name>.choices]` overrides discovery. If a Pi session has not reported its model list, or the linked Codex profile has no catalog or cache yet, Config keeps model selection unavailable. It retries automatically for up to about seven seconds; if the source is still unavailable, tap **Refresh model list** after it becomes available. For Pi, rerun `rex-tg install --only pi` after upgrading and restart the Pi session to load the updated extension. Config uses the same queue as the commands below. It does not change defaults for new sessions. If the topic switches to another session, reopen Config before making a change.

- `/model` and `/effort` with no value show the current value and buttons. `/model opus` or `/effort high` set a value at once. Use `/model <name>` for a model that has no button.
- rex-tg types the agent's own command, such as `/model opus`, like a message. It waits until the agent is idle, and every safety check applies. A button press gets no 👀 on your message, but the bot says "⚙️ Sending …". The agent writes no prompt for a slash command, so the 👍 comes as soon as it is typed. This holds for every slash command you send to the agent, such as `/restart`.
- The commands by agent:

| Agent | `/model <v>` types | `/effort <v>` types | Values of `/effort` |
| --- | --- | --- | --- |
| Claude Code | `/model <v>` | `/effort <v>` | `low`, `medium`, `high`, `xhigh`, `max` |
| Codex | `/model <v> --reasoning=<effort>` | `/model <model> --reasoning=<v>` | `low`, `medium`, `high`, `xhigh`, `max` |
| pi | `/model <v>` | `/thinking <v>` | `off`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max` |

- A model name may use letters, digits, and `. _ : / [ ] -` only, up to 80 characters. Anything else is refused, because the text goes into a terminal.
- rex-tg learns the current values from the transcript, so they show after the agent's first reply. Codex needs both values to change one. Before its first turn, rex-tg answers "send a message first".
- Buttons for the model: Claude Code has `opus`, `sonnet`, `haiku`, and `fable`. Codex has the models in `~/.codex/models_cache.json`. pi has none, because it knows hundreds of models. Set your own with `[agents.<name>.choices]` (see Configuration).
- `//model` still sends `/model` to the agent unchanged.

### /at (legacy schedules)

- New schedule creation is retired. /at <time or delay> <text> explains that new reminders belong in Panel → Automations and stores nothing.
- /at with no text lists existing schedules in this topic, and /at cancel <n> removes one. This preserves access to schedules created by older versions.
- Existing schedules continue under their original rules across restarts. When due, they queue the text like a typed message and apply the normal safety checks; they are removed when sent, cancelled, or their topic closes. A schedule is sent at most once.

### Progress and answers

- Only two kinds of message make a sound: the agent's answer (its first message) and a prompt that waits for you (an alert or its reminder). Progress, notices, the waiting notice, and replies to commands come silently. `/mute` makes a topic's answers and reminders silent too. An alert still makes a sound.
- Quick replies are buttons under each answer that send their text to the agent with one tap, as if you typed it. They are off by default. Set them with `[display] quick_replies`, such as `["Continue", "Yes", "Run tests", "Commit"]`: at most 8, each 1 to 64 characters. They sit two to a row, and the 📄 and 📝 buttons one to a row, so a phone shows their labels whole. A quick reply waits like any typed message, for example while a prompt is open. An answer that comes as a `.md` file has no buttons.
- In progress mode, a turn still running after 5 seconds by default gets one silent `⏳ Working…` message. It contains no agent text, tool names, labels, output, or elapsed time. rex-tg sends no Telegram typing action for agent progress.
- The working message is static. It does not change when the agent uses tools, blocks on a prompt, or receives another message. It does not move below later messages. On recovery, rex-tg edits an active progress message from an older version to remove its old details; another restart before the turn ends may safely repeat the edit. A reply to a steered Telegram prompt is sent as a separate answer. If that reply is queued before Working appears, the turn skips Working. An existing Working message stays unchanged.
- At the end of a turn, a retained progress message becomes a short summary: `✅ Done`, `⏹ Interrupted`, `🔴 Stopped`, or `❌ Error`. It contains no agent text or tool details. A turn that ends with an answer before `[display] summary_after` (2 minutes by default) deletes the progress message instead, leaving just the answer. Errors, stops, and interrupted turns keep their summary.
- `[display] progress_edit_interval` and `progress_animation` are accepted for compatibility with older config files, but static progress ignores them. The final summary edit is immediate. No typing-action calls or routine progress edits are sent; recovery may normalize an older message once.
- The sender's legacy progress-edit budget remains for compatibility. The final summary edit is not counted against it.
- A long answer comes as several messages of about 1500 characters, split at paragraphs and headings like a chat, never inside a code block, and without `(1/2)` numbers. Only the first one makes a sound. `message_length` sets the size (300 to 4000; 4000 splits only when Telegram's limit needs it). An answer that would take more than 6 messages comes in fuller ones, up to 4000 characters each. In rex-tg's own format, an answer longer than 16000 characters comes as a `.md` file.
- While the agent writes, the text shows at the bottom of the topic as a draft, Telegram's preview of a message being written. pi's text grows word by word. Claude Code and Codex show each finished block, because they write nothing earlier. A draft never becomes a message: the answer replaces it. Final mode shows no drafts. Drafts are off by default; set `stream = true` to turn them on. `stream_interval` sets how often the draft changes: `1s` is the default and the fastest, because drafts share Telegram's budget of about one message a second in a chat; a larger value such as `"3s"` leaves more of it to answers.
- Images named in a final answer come by themselves, as photos, up to 10 per answer. Set `send_images = false` to turn this off.
- When the answer names no image file, the images that the agent looked at during the turn come after it instead: the pictures in its tool results, such as a screenshot that it read with its `read` tool. This works for pi and Claude Code. The last 4 come (`turn_images`, 0 to 10; 0 turns this off), each image once. A photo that you sent from Telegram is never sent back. The pictures are saved for 3 days in the `shown` folder of the state folder, readable only by you.
- Files go to Telegram only from the agent's folder, your home folder, or a temporary folder, never from a hidden place such as `~/.ssh` or `.env`, or from `~/Library`. A tap checks the place again before the file goes.
- Other files named in a final answer (`pdf`, `csv`, `tsv`, `html`, `htm`, `xlsx`, `docx`, `pptx`) come only when you ask: a silent `📎 Files in this answer` message groups them by folder, numbers each filename, and puts each size on the next line with a blank line between items. Buttons show the action and number: `👁 1` previews, `📎 1` attaches, and `📋 1` copies the full path. Telegram supports copy buttons only for paths up to 256 characters. When Mini App Files is enabled, files inside the agent’s working folder can open directly in the Files viewer. The attachment button also works without the Mini App. Change the types with `send_files` (`[]` turns the offers off).
- Work on the Mac: when you type in the pane on the Mac, the topic gets one silent notice, `💻 In use on the Mac`, instead of the prompts and replies. The notice shows the latest prompt. It skips routine working/done changes but still reports errors and stops. `📄 Last answer` or `/last` posts the newest held answer once. If there is no held answer, rex-tg says so. `/last` also shows the later Mac chats of this session in the topic, until `/last off` or a new agent session; the button only posts the answer. Write in the topic to go on in Telegram: from then on, replies come as usual. Permission prompts still come.
- Set `mac_notice = false` to show Mac turns instead. `💻 You (on Mac)` then shows the prompts typed on the Mac. Prompts that no person typed, such as Claude Code's task notifications, are not shown. Set `show_mac_prompts = false` to hide all of them.

### Permission prompts

- Tap a button to send its key to the pane. The buttons go away when the prompt ends. A button of an old prompt is refused.
- If Rex reports a blocked state without a prompt kind, rex-tg shows answer buttons only when the screen parses as a question or an exact `Do you want to proceed?` prompt with both Yes and No choices. This works across runtimes, including CUX/Claude. Unknown screens, including typed permission screens, still get a redacted alert with no buttons by default; rex-tg does not guess what to press. An explicit `[[agents.pi.answers]]`, `[[agents.claude.answers]]`, or `[[agents.codex.answers]]` list can supply fallback choices only for a typed permission screen when `allow_unknown_permission_answers = true`. Answer an unrecognized prompt on the Mac.
- `/approve` and `/deny` answer the open prompt too. `/approve` presses only a clearly labeled, one-time Yes/Allow choice; if there is no clear choice, tap the button you want. It never chooses a lasting permission by default. `/deny` presses Esc, which both Claude Code and Codex read as "no, wait for me"; it never presses an answer that allows, makes a lasting rule, or starts something else.
- Reminders: when a prompt waits for 10 minutes, the topic gets `⏰ Still waiting for your answer`, as a reply to the prompt. More reminders come 10 minutes after the one before, at most 3, and each one replaces the one before. They go away when the prompt ends; a reminder that Telegram did not confirm, or that could not be deleted, stays, and its `✓ Dismiss` button removes it. Set `[alerts] remind_after` and `reminders` to change this, and `remind_after = "0s"` to turn them off.
- Questions that allow free text get a `✍ Other…` button. Your next message becomes the answer. This is not tested yet (spike S2).
- Time limits: a Claude Code safety check blocks the request by itself after a while (`automatically block this request in 2:00`). The alert then says `⏳ Answer within 2:00 (by 07:00:57)`, one reminder comes 30 seconds before, and if the time runs out the topic says `⌛ Blocked`.
- Reply to a permission prompt with text to answer No with a note: rex-tg refuses it with Esc, then types your text as your next message, when the agent waits for it. A reply that starts with yes, ok, ya, iya, lanjut, or gas presses nothing: tap Yes for that. It works like Claude Code's "Tab to amend" for No, and Codex's "No, and tell Codex what to do differently". For Yes with a note, tap Yes and send the note as a message.
- Codex prints the key of each answer, such as `(y)` or `(esc)`; its buttons press that key.
- Alerts read like the prompt: who asks, what it wants to do (the command in monospace), warnings, and the question in bold; the answers are the buttons. Once answered, an alert shrinks to one line with the question and your answer, so old prompts do not fill the topic.
- A Claude question offers `Chat about this`: tap it to talk the question over instead of answering. On a question with previews, the button is `💬 Chat about this`; rex-tg moves the cursor there and presses Enter.
- Claude Code questions (including CUX) show one button per row. Wrapped context appears as prose, with descriptions below bold choices. Tap an answer, or reply with text to give your own answer ("Type something"). For answers to tick, the `☐` buttons tick them and `Next ➡` goes on. With several questions, each next one, and the "Submit answers" page, comes as its own alert.
- pi asks nothing before it acts, but an extension can open a dialog (`ctx.ui.select` or `confirm`, such as `/goal-clear`). pi reports it as blocked, and the alert is a question with one button per answer. A tap moves the cursor to that answer, one key at a time with the screen read after each, and presses Enter. The alert stays while the dialog is on screen, and closes when it goes. A reply with text answers nothing: tap an answer, or `Esc`. A dialog with a text field (`input`, `editor`) is not read: answer it on the Mac.
- The review page of several questions (`Review your answers`) lists each question and its answer, as `• question` and `→ answer`. Its buttons are `1 Submit answers`, `2 Cancel`, and `Esc`. Tap `1 Submit answers` to send the answers.

| Agent | Buttons | Reply with text |
| --- | --- | --- |
| Claude Code | `1 Yes`, `2 Yes, and don't ask again …`, `3 No`, `Esc` | No (Esc) + your note |
| Claude Code question | one per answer (☐ to tick, `Next ➡`), `Esc` | your own answer ("Type something") |
| Codex | `Yes, proceed` (y), `don't ask again` (p), `No …` (Esc) | No (Esc) + your note |
| pi extension dialog (a select, or a confirm) | one per answer, `Esc` | — (tap an answer) |

### `/screen`

- `/screen [lines]` in a topic sends the pane's screen as a picture, without sound. Light text on a dark background is easy to read on a phone. The caption has the topic name and the time.
- `[lines]` is how many of the bottom lines to show: 30 by default, at most 80. A picture holds at most 60 lines and 200 columns; rex-tg keeps the bottom lines.
- The text is redacted first, as for every screen, so no secret is drawn.
- The font is Menlo (macOS). For characters that Menlo lacks, it falls back to Apple Symbols, Arial Unicode, and Hiragino Sans GB. Emoji use Apple Color Emoji. A character that no font has shows as an empty box. Without Menlo, a small built-in font is used.
- `/screen text [lines]` sends monospace text of up to 80 lines; longer text keeps its last 3800 characters. `text` and the number can come in either order. rex-tg also sends text when it cannot make the picture or Telegram refuses it.
- If the send fails and the outcome is unknown, rex-tg does not send it again. Ask `/screen` again.
- With the Mini App set up, the picture has a `🖥 Live screen` button. It opens the pane's screen in the Mini App and reads it again every 2 seconds while the page is open (see [Mini App](#mini-app)).

### `/files`

- `/files` in a topic answers with a `📂 Browse files` button. It opens the agent's folder in the Mini App as a folder tree: the top folder of its git repository, or its working folder when that is not in a repository.
- It needs the Mini App. Set `[miniapp] files = false` to turn it off.

### `/changes`

- `/changes` in a topic says what changed in the agent's git repository, in three ways:
  - **Not committed**: the files that differ from the last commit, staged or not, and new files that git does not ignore.
  - **This branch**: everything since the branch left the main branch (`origin/main`, or `main` or `master`), committed or not. This shows work that an agent already committed.
  - **Last turn**: what the agent's last turn changed, even when that turn committed it. A turn that changed nothing shows nothing. Git may clean up a turn's snapshot after about two weeks; then that turn is not offered. It needs `[display] show_changes`, which takes a snapshot when a turn starts and ends.
- When any of them has changes, a `📝 View changes` button opens them in the Mini App. There you pick one of the three, see the changed files as a folder tree, and tap a file to see its diff.
- It needs the Mini App. Set `[miniapp] changes = false` to turn it off.

### `/rt` (control panel)

- `/rt` answers with a `🎛 Open control panel` button. It works in the main chat and in a topic. `//rt` in a topic sends `/rt` to the agent.
- The panel has five tabs: `Agents`, `Topics`, `Board`, `New agent`, and `Automations`. It remembers the last one on the phone.
- `Agents` lists the agents in Rex panes, the ones that wait for you first, like `/agents`. Each row shows the name, runtime, pane number, state and age. A distinct Rex label appears alongside the runtime. Expand the row to read long labels in full. Tap `👁` to open a read-only peek of the latest 10 transcript messages; it hides reasoning and tool output, refreshes while open, and never marks a Board item as opened. Tap the row to see its other actions; `Expand all` opens every row. The chips at the top count the agents by state (`1 waiting · 2 working · 2 idle`); tap them to show only those. The search box finds an agent by name, folder, runtime, session title, Rex session, pane name, or pane ID. You can group the list by state, folder, or Rex session. The list is read again every 5 seconds while the panel is open; open rows stay open.
- Agent details omit repeated names. They show the folder, session title, distinct Rex session and tab names, `💻 on the Mac`, and `topic offline`. Its actions:
  - `↗ Open / reconnect` asks rex-tg to validate the topic before opening it. If Telegram confirms that it was deleted, rex-tg detaches the local link and does not recreate the topic. The linked Rex pane stays open because Rex has no atomic occupant-guarded close. An agent without a topic has `＋ Connect to Telegram`; it makes a new topic for that existing session. Both actions close the panel after opening the topic. A row also has a shortcut with the same validation.
  - `🖥 Screen`, `📂 Files`, and `📝 Changes` open the topic's live screen, its files, and its changes in the Mini App, as `/screen`, `/files`, and `/changes` do. `‹ Panel` or Telegram's back button goes back to the panel. They need a topic; Files and Changes also need `[miniapp] files` and `[miniapp] changes`.
  - `✏️ Rename` renames the topic, the Rex pane, and its tab, like `/rename`. `Auto name` names them after the session again. An agent without a topic gets its pane and tab renamed.
  - `🔌 Unlink` stops mirroring the session, like `/unlink`. The topic stays as history. The panel asks first.
- `Topics` lists every topic that rex-tg mirrors, live or stopped, with its Rex pane name and ID when the pane is available, plus distinct session and tab names in the details. Tap `👁 Peek` for the same read-only transcript preview, including for a stopped topic whose exact session history remains available. Other actions are `↗ Open topic`, `✏️ Rename` (the topic, the pane, and the tab, as `/rename`; it needs a running agent), and `🔌 Unlink`. Filter it by live or stopped, or search it. `Clean up stopped` unlinks every topic whose agent stopped, after a confirm, as `/unlink` would in each; the topics stay in Telegram as history.
- `Board` shows one card for each linked session, with its topic name, Rex pane identity, agent, folder, and Rex state. `👁 Peek` opens a read-only transcript preview without opening Annotate or marking a `Done` card as seen. Its five statuses are `Working`, `Waiting` (the agent needs an answer or permission), `Idle`, `Done` (finished but not yet opened), and `Needs attention` (errors or missing/unknown states). Error details remain on each card. Opening Annotate from a `Done` card marks that exact topic/session as opened; it then appears under `Idle` on this and other devices. The keyboard-accessible filter and column counts use the same five statuses. Tap a card to open Annotate for that exact topic and session. If the link changed, the page refuses to open another session or create a topic, then tries to refresh the Board. If loading fails, the Board keeps the last good data and offers **Try again**. `‹ Back to Board` restores the scroll position and focuses the original card when it is still present. All Mini App pages use a centered, width-limited container on iPad and desktop; phones keep the full-width layout.
- `New agent` starts an agent in a new Rex tab, like `/new`. Pick the agent, then a folder: one from the list of folders, or one that you find with the folder explorer. The list has the folders in `[rex] new_folders` (📌) and the folders where agents ran recently. `✕` removes a recent folder from the list, and `Clean up` removes them all, also the ones further down; pinned folders stay. A removed folder also leaves `/new`'s buttons, and comes back when an agent starts a new session there. An agent that keeps running there does not bring it back. The explorer starts in your home folder and never leaves it. Tap a part of the path at the top to go back to it, or type in the filter to narrow the folders. A `GIT` badge marks a git repository. macOS asks on the Mac before rex-tg reads Desktop, Documents, or Downloads; until you click Allow there, such a folder does not open (see [Troubleshooting](#troubleshooting)). It shows folders only, not files, and a link to a folder only when the folder is inside your home folder too. `Hidden` also shows names that start with a dot. The panel's own bar at the bottom starts the agent, such as `Start Claude Code in ~/work/app`. It does not use Telegram's main button, because on iOS Telegram's bar is see-through and the page shows through it. The panel starts an agent only in a folder inside your home folder, or in one that `/new` offers; use `/new <agent> <folder>` for any other folder. The progress and the new topic come to the main chat. The start notice includes the Rex pane ID. The panel goes to `Agents` and shows `Starting …` with the Rex pane ID until the new agent is in the list; then it opens and marks that agent.
- While typing is paused, the panel says so. `/pause` and `/unpause` stay chat commands, so init data that leaked cannot undo a `/pause`. The panel starts no agent while typing is paused.
- Each tap acts at most once. The page sends a random id with each action, and rex-tg keeps the ids for a day, so a request that the network repeats does nothing a second time. When rex-tg cannot say yet how an action ended (it was busy, or the action still runs), the panel says so. Tap again to ask: the page sends the same id, so the action does not run twice.
- Signed panel reads accept owner init data up to 24 hours old; signed actions need data from the last hour. Close and reopen with `/rt` if it expires. A keyboard-key launch uses the current key and allowed tailnet login instead; it can run validated panel actions too. `/rekey` revokes the key.
- It needs the Mini App. From the Telegram reply keyboard, open Panel → Board → **Open in browser** to land directly on the Board in a regular browser. The shortcut is available when the Panel was opened with the keyboard key. You can also open the configured HTTPS Mini App address as `/app?k=<current keyboard key>&go=panel` while connected through Tailscale Serve. This is the existing key-authenticated Panel button route, not a separate public route: with the default `tailnet_only = true`, the request must come through Tailscale Serve and use a trusted Tailscale login, as described in [Who may open a page](#mini-app). The key is a bearer secret in the URL; do not share it, and use `/rekey` if it leaks. Panel actions remain validated and deduplicated.

### Automations

- **Create and approve.** Open Panel → Automations to create a draft. A draft never runs until you review and approve it. Editing an enabled item pauses future triggers and returns the changed definition to review. You can pause, resume, or delete it. Deleting does not cancel a run already in progress.
- **Triggers.** A one-time run can be scheduled up to one year ahead. Repeating intervals are 1–10,080 minutes. Weekday triggers use a clock time and an IANA time zone. Recurring items need an expiry within 90 days. A file-ready trigger is a Pi task that polls a regular JSON file no larger than 4 KiB inside your home folder every 5–1,440 minutes. It expects a record with generation and ready fields, for example {"generation":"build-42","ready":true}. Approval records the current value as the baseline, and a new ready generation triggers once.
- **Actions.** A reminder posts its text to the originating topic and never starts an agent turn. A Pi task uses the reviewed prompt as its task input in a text-only preset; Pi's system instructions still apply. It has no tools, extensions, MCP servers, skills, project files, or saved session. It runs for at most 5 minutes and captures at most 32 KiB; rex-tg retains up to 3,500 characters of a Pi result. Reminder text is sent in full (up to 4,000 bytes). A long Pi notice shows a 500-character preview; the full stored result is in Panel → Automations. Only one automation run executes at a time. Pi uses the configured model account, so provider charges may apply.
- **Exact origin and recovery.** Each item belongs to its original conversation and topic. Results are sent there only while that exact topic still belongs to the same session. If the link changed, the result stays in Panel → Automations; rex-tg never redirects it to a replacement topic or starts another turn. A run interrupted after it starts is marked unknown and is never retried automatically. The Panel keeps that acknowledgement available even if a later occurrence is skipped. Acknowledge the unknown outcome to allow later occurrences; this does not retry that run.
- You can keep up to 50 non-deleted items and 200 retained definitions. Finished and deleted history is removed after 30 days. /pause pauses Pi launches but not reminders; outgoing results are still delivered.

### Files and photos

- Photos and files are downloaded up to `max_upload_mb` (20 MB). They are saved under the state folder, and their path is typed into the pane with your caption. If a download fails, or a restart interrupts it, tap **↻ Retry download** on the error message. A failed retry offers the button again; a successful retry queues the file once.
- At most four uploads are processed at once, including voice transcription and retry downloads. When busy, files keep a retry button; voice notes ask you to send them again shortly. If a restart interrupts transcription before it is queued, rex-tg posts one notice asking you to resend the voice note. It does not type it automatically.
- Claude Code turns the path of an image into an attached image.
- Stickers, videos, and other kinds get the reply `Only text is supported for now.`
- Edited messages are not sent to the agent. The bot says so.

## Configuration

rex-tg reads `~/.config/rex-tg/config.toml`. The file is optional.

- You only need the lines you change.
- An unknown key is an error. rex-tg names the key.
- A leading `~` is expanded in `rex.cli`, `rex.new_folders`, `state.dir`, `voice.hex_cli`, and `agents.claude_exec_glob`.
- Restart the daemon after a change: `launchctl kickstart -k gui/$(id -u)/local.rex-tg`.

Every key, with its default:

```toml
[telegram]
api_base = "https://api.telegram.org"  # Telegram Bot API address. Keep the default.
proxy = ""                              # Proxy for Telegram: http, https, socks5, or socks5h URL. Empty uses HTTPS_PROXY or ALL_PROXY.
fallback = true                         # Used only with proxy: switch to the direct route when the proxy fails, and back.
rate_per_second = 1                     # Messages per second for the whole chat.
rate_burst = 5                          # Messages that may be sent at once above that rate.
long_poll = "60s"                       # getUpdates wait, whole seconds from 1s to 60s.

[rex]
cli = "/Applications/Rex.app/Contents/Helpers/Rex Server.rex/Contents/MacOS/rex"  # Default finds the installed Rex CLI; this is its fallback path.
scan_interval = "30s"                   # How often rex-tg scans the Rex panes, as a backup to Rex events.
new_session = "rex-tg"                  # The Rex session where /new and `rex-tg new` open tabs.
new_folders = []                        # Folders that /new always offers first, such as ["~/work/app"].

[agents]
auto_open_topics = true                 # Open topics for fresh `rex-tg new` launches only.
pi_argv0 = ["pi"]                       # Process names (argv0) that mean a pi pane.
claude_argv0 = ["claude", "cux"]        # Process names that mean a Claude Code pane. cux runs claude as its child.
claude_exec_glob = ["~/.local/share/claude/versions/*"]  # Claude Code program paths.
codex_names = ["codex"]                 # Process names that mean a Codex pane.

[agents.pi]
launch = ["pi"]                         # What /new runs, one word per item, as if typed in a terminal.
paste_enter_delay = "300ms"             # Wait between the paste and the Enter key.
interrupt_keys = ["escape"]             # Keys that stop the current turn (/interrupt).
while_working = "steer"                 # What Enter does while the agent works: steer, queue, or unknown.
allow_unknown_permission_answers = false # Keep unknown permission screens no-action by default.
answers = []                            # Empty by default; pi has no fallback choices.

[agents.pi.choices]                     # Optional. Buttons of /model and /effort, by command name. Replaces the agent's own list.
model = ["anthropic/claude-sonnet-5-5", "openai/gpt-6-sol"]   # Same for [agents.claude.choices] and [agents.codex.choices].

[agents.claude]
launch = ["claude"]
paste_enter_delay = "300ms"
interrupt_keys = ["escape"]
while_working = "steer"
allow_unknown_permission_answers = false  # Keep unknown permission screens no-action; opt in only for known keys.

# Fallback choices are empty by default. Add [[agents.claude.answers]] only
# for a permission prompt whose keys and effects you know, and set the opt-in above.

[agents.codex]
launch = ["codex"]
paste_enter_delay = "300ms"
interrupt_keys = ["escape"]
while_working = "steer"
allow_unknown_permission_answers = false  # Keep unknown permission screens no-action; opt in only for known keys.

# Fallback choices are empty by default. Add [[agents.codex.answers]] only
# for a permission prompt whose keys and effects you know, and set the opt-in above.

[display]
mode = "progress"                       # progress, block, or final.
backfill = 3                            # Final answers to post when a topic opens.
show_mac_prompts = true                 # Post prompts that you type in the pane on the Mac (when mac_notice is off).
mac_notice = true                       # Hold turns typed on the Mac behind one notice, until you write in Telegram.
progress_delay = "5s"                   # Wait before the progress message appears.
progress_edit_interval = "1m"           # Accepted for compatibility; static progress ignores it.
progress_animation = "0s"              # Accepted for compatibility; ignored.
summary_after = "2m"                    # Keep the "Done" summary only for turns this long or longer; shorter ones leave just the answer. "0s" keeps every summary.
send_images = true                      # Send the image files that a final answer names.
turn_images = 4                         # When it names none, send the last N images that the agent looked at in the turn (0 to 10; 0 is off).
send_files = ["pdf", "csv", "tsv", "html", "htm", "xlsx", "docx", "pptx"]  # Other file types that a final answer offers, with a button to send each.
quick_replies = []                      # Buttons under each answer that send their text to the agent, such as ["Continue", "Yes"]: at most 8, 1 to 64 characters each. Off by default.
show_changes = true                     # A button under an answer that shows what the turn changed (needs [miniapp] url).
message_length = 1500                   # About how long one message of a long answer is (300 to 4000).
stream = false                          # Show the agent's text while it writes, as a Telegram draft.
stream_interval = "1s"                  # Least time between two drafts of a topic. 1s is the fastest: Telegram allows about one message a second in a chat.

[alerts]
remind_after = "10m"                    # Remind of an unanswered prompt after this, and again each time it passes. "0s" turns reminders off.
reminders = 3                           # The most reminders for one prompt.

[input]
queue_expiry = "30m"                    # A waiting message expires after this time.
join_window = "300ms"                   # Messages that arrive this close together become one prompt.
join_window_long = "1500ms"             # Join window when a message is 4000 characters or longer.
busy_after_typing = "15s"               # After a message is typed, the pane counts as busy for up to this long.
while_busy = "steer"                    # A message sent while the agent works: "steer" joins the current run, "wait" waits until idle.
max_upload_mb = 20                      # Largest photo or file to download from Telegram.

[miniapp]
url = ""                                # The Telegram Mini App's public https:// address. Empty disables it; rex-tg open still serves the loopback Board.
listen = "127.0.0.1:8770"               # Its local address.
answer_preview = 3000                   # Long-answer preview threshold; split-prone answers use a page too. At least 2000.
files = true                            # /files opens a read-only browser of the agent's folder in the Mini App.
changes = true                          # /changes shows what changed in the agent's git repository in the Mini App.

[voice]
enable_stt = true                       # Turn local voice-note transcription on.
auto_process_stt = true                 # Transcribe new voice notes automatically.
disable_stt = false                     # Turn transcription off after Hex is installed.
hex_cli = ""                            # Hex CLI path; empty discovers it automatically.
language = ""                           # Optional language code supported by Hex's selected model.

[state]
dir = "~/.local/state/rex-tg"           # Database, spool, logs, and uploads.
```

Unknown prompt layouts have no answer buttons by default, even if an older config still contains fallback answers. A typed permission screen can use `[[agents.pi.answers]]`, `[[agents.claude.answers]]`, or `[[agents.codex.answers]]` only when `allow_unknown_permission_answers = true`; set it only when you know what those keys do. Fallback choices do not apply to questions or untyped prompts.

### Dashboard

Run `rex-tg dashboard` on the Mac. Like `rex-tg open`, it uses a one-use local ticket and works without a Mini App URL. With the Mini App enabled, send `/dashboard` as the paired owner to open the same page in Telegram. The browser path is `/dashboard`; a URL alone does not grant access. Reopen from the CLI or Telegram if authentication expires.

The page is read-only. Current queue counts, the running daemon version, uptime, active agent panes and any Telegram hold describe **now**, not the selected interval. Queue and pane samples can lag by a minute. History starts when collection starts. The first flush can take up to a minute. A gap is not zero traffic. The daemon can lose the unfinished interval on a crash; it does not reconstruct counts from chat history or logs.

- Traffic counts outbound HTTP attempts, not successful messages. Long polls include normal empty responses. Retries and fallback requests are attempts too. Outcomes count completions, so a long poll can start and finish in different windows.
- Delivery counts logical outbox state changes, not parts. A sent time is confirmation recorded by the bridge, not when the owner read the message. An unknown result stays uncertain. Network recovery does not clear a Telegram hold.
- Rate limits count Telegram responses, not local refusals during a wait or an agent provider's quota errors. A transport failure starts an observed disruption; the next confirmed response ends it. A route switch is not proof of recovery. This interval measures observations, not continuous reachability.

Phase 2 activity comes from committed turn diagnostics and board decisions, not transcript text or message counts. Starts and completions are counted independently, so a turn can start in one interval and end in another. A completion is one of `final`, `error`, or `interrupted`; these are separate outcomes of the same completed-turn total. Active turns are a current gauge. Visible answer parts mean queued content, not confirmed delivery. Tool names are reduced to fixed categories. Duration p50/p95 values use mergeable histogram buckets and include a sample count; the top bucket is shown as `5m+`. Activity from a transcript batch is observed only after its cursor, tracker snapshot, and outbox rows commit together. A failed batch emits no activity; its retry counts once when it commits. Restart resumes the saved cursor and does not count committed events again. The first terminal outcome wins for that turn, so a late final answer after `interrupted` does not add another completion. If collection begins after a turn's start, the outcome still counts, but `started` remains zero and no duration sample is recorded.

Efficiency uses only intervals with both traffic and activity coverage under the same polling setting. Requests per turn is non-poll HTTP attempts divided by completed turns. Progress overhead is actual progress HTTP attempts divided by all non-poll attempts. The dashboard shows both counts. Daily rollups retain the matched duration and each numerator/denominator component before aggregation; they do not average interval ratios. Activity totals include earlier polling settings, while efficiency remains limited to the current setting. These are aggregate workload ratios, not attribution to a runtime or individual turn. A positive denominator and zero numerator is `0`; a missing intersection or zero denominator is `N/A`. It also separates poll-only, active-traffic, and no-request covered time. Poll-only time does not show that a user was inactive, and missing time is not counted as quiet.

Board decisions distinguish updated content, unchanged content, superseded work, suppressed work, and failures. An updated decision is a confirmed content change. Board edit HTTP attempts are separate. Suppressed work is not a measured API saving.

The incident timeline can be filtered by the selected reporting range, category, and status. A transport failure starts a network incident; only a confirmed normal response resolves it. Route changes do not. A Telegram 429 observation is distinct from a method cooldown and a chat-wide hold. The timeline groups 429 observations by method and five-minute bucket and merges overlapping cooldowns for one method. These are proposed display boundaries, not alert rules. Unknown delivery uses aggregate outstanding counts and committed transitions, never message IDs. Coverage gaps and unconfirmed recovery remain `unknown`. A daily aggregate can show that a day was only partly covered, but cannot locate the missing interval; it is shown as an unknown day envelope with no inferred duration. No end time is invented. Incidents follow UTC time and are clipped to the selected interval; a local midnight or DST change does not reset them.

Local anomaly detection uses proposed observation rules; it is not alerting. It compares complete UTC five-minute buckets only with earlier covered buckets at the same polling setting. It needs 12 samples from the preceding 24 buckets. A bucket breaches when non-poll attempts are at least 20 and at least three times the median; the absolute floor applies when the median is zero. Two consecutive breaches create a neutral informational observation. Two consecutive covered normal buckets resolve it. A gap breaks the streak and cannot resolve an open observation; a polling-setting change starts a new baseline and leaves the old state unresolved or unknown. Daily summaries do not have the fine-grained history needed for detection. These proposed rules have synthetic-fixture coverage; measured real-traffic accuracy is not claimed. Anomaly observations do not change dashboard health status, send alerts, or take action. User approval is required before adding alerting based on a comparable series, zero-baseline rule, outage start criterion, grouping boundary or threshold calibration.

**Compare & export** puts two periods or two versions side by side. Choose Today vs yesterday, the last 24 hours, 7 days or 30 days, or custom dates. Compare with the preceding period or with another recorded version in the same range. The page shows the exact bounds, the timezone, the resolution, covered time, the versions and the poll timeouts of both sides.

- Rates use covered time only. 120 requests in two covered hours are 60 per hour; 90 in one covered hour are 90 per hour. Nothing is extrapolated over a gap.
- Percentages change in percentage points (pp). A change from zero is "New". A missing value is "Not available", never zero.
- Today is compared with the same elapsed part of yesterday. A range with daily totals leaves out today, because a partial day cannot be compared with complete days.
- Both sides use the same resolution. Five-minute detail serves about the last 30 days. If either side is older, both use complete reporting days. Two 30-day periods always use daily totals.
- The page warns when coverage, poll timeout, traffic mix or the number of turns differs. A difference does not show its cause.
- Unlike the Efficiency panel, a comparison includes all poll timeouts of a period and says when they differ.
- After a change of the reporting timezone, old daily totals keep their old day bounds. An exact comparison with them is not available. Recent detail is regrouped.
- p50 and p95 are upper edges of histogram buckets. They are not shown when samples with different bucket edges are mixed.

The heatmap shows the rate per covered hour for each weekday and hour of the current side. It needs five-minute detail, so older days are left out and never guessed. Hatched cells have no data; `0` means covered and quiet. A repeated hour at a clock change adds up both passes; a skipped hour does not exist.

**Download CSV** and **Download JSON** save the comparison shown on the page. Each download is a new authorized read. If the stored data was revised in the meantime, the page refreshes first. Files hold only the aggregates of the page: no messages, names, identifiers or raw records. The daemon keeps no copy and never sends the file through Telegram. The Telegram apps for iPhone and Android show a note instead of a download: run `rex-tg dashboard` on the Mac and download there. This block is an assumption about those apps; it was not tested on a phone. Telegram Desktop may try the download.

Limits: 365 reporting days, 50,000 breakdown values, 16 MiB for each file and 3 seconds of database time. A larger request is refused; you never get a partial file. See [the file formats](implementation.md#dashboard-exports).

New Phase 2 fields start at deployment and are not backfilled from conversations or logs. The authenticated summary API returns schema 3; it remains read-only and private. History is local to `<state.dir>/metrics.db`. Detail covers up to 30 days and daily totals up to 365 days. Select a calendar date for a daily summary. Rolling 24 hours differs from Today. The reporting zone defaults to the Mac's named timezone captured at initialization. Override it in the config and restart the daemon:

```toml
[dashboard]
timezone = "Asia/Jakarta"
```

Use a named IANA zone. Removing the override restores the saved default. If the Mac's named zone cannot be detected at first boot, a valid override still works. The default remains unset until system detection succeeds; removing the override before then requires fixing the system zone or supplying another valid override. This does not change reminders or scheduled work. An old daily total cannot be shifted to a different timezone without detail. Before downgrading to a build without dashboard support, back up your config and remove the unsupported `[dashboard]` section. Keep `rex-tg.db` in place. Do not restore an old delivery database to recover optional statistics. A newer unsupported metrics schema disables these statistics, not delivery. To start fresh, stop the daemon and move only `metrics.db` and any `metrics.db-wal` / `metrics.db-shm` sidecars aside together. Keep the delivery DB and its sidecars untouched. An abrupt stop can lose the open metrics bucket (up to five minutes); missing coverage is never reconstructed from conversations or logs.

### Mini App

The Mini App shows what does not fit a chat message. Its pages open from buttons, and only for you:

#### Open the Board on this Mac

Run `rex-tg open` in a Mac terminal. It starts or wakes the daemon if needed, then opens the existing Agent Board in your default browser. Pair the bot first and keep at least one Rex agent linked to a Telegram topic. This works even when the Telegram Mini App's `url` is empty; `[miniapp] listen` must be a fixed loopback address such as `127.0.0.1:8770`.

The browser gets a one-use ticket that expires after two minutes. The page removes it from the address bar and exchanges it for an eight-hour, HttpOnly, SameSite=Strict session cookie. Board reads and actions require that cookie and a direct loopback connection. The local page does not load Telegram's Web App script or use the keyboard key. The loopback listener is still reachable by other software running as your Mac user; it is not a security boundary against local processes.

The Board shows linked sessions and Rex status, opens Annotate for the exact topic/session, and can send a prompt to that session. Prompts use the normal delivery checks and durable action IDs. A same-origin browser lock prevents two Board tabs from sending at once; browsers without Web Locks fail closed. An uncertain result keeps the same ID for a safe check or retry. Phone access still uses the Telegram Mini App below. The existing **Open in browser** action remains available when you open the keyed Board from Telegram.

- `📄 Whole answer`: an answer longer than `[miniapp] answer_preview` (3000 characters by default) shows a 200-character teaser in the chat so the button stays near the top. The whole answer, with its tables, code, and Mermaid diagrams, is in the Mini App, where you can add notes to it and send them to the agent ([Annotate](#annotate)). When your owner Tailscale login is known or listed in `tailnet_users`, the **Open in browser** button above the answer opens it read-only in an external browser. Such an answer is not sent as one chat message. An answer that would split into multiple chat messages also opens as a Whole answer page, even when it is shorter than this setting.
- `📝 2 files · +40 −12`: what the turn changed in the agent's git repository, file by file. rex-tg takes a snapshot of the working files (tracked and new, not ignored) when a turn starts and when it ends with its answer. The snapshots use a copy of git's index, so your own index stays as it is. They write objects into the repository, which git cleans up later. Other agents that work in the same repository at the same time show up in it too. Secrets are removed from the diff. A folder that is not a git repository gets no button. Set `[display] show_changes = false` to turn it off. A repository with more than 300 new files that are not ignored, or more than 20 MB of them, gets no button: the snapshot would be slow.
- `🖥 Live screen`, under a `/screen` picture: the pane's screen with its colors, drawn as a terminal (xterm.js), read again every 2 seconds while the page is open, and not while it is hidden. It fills the phone's height and keeps the bottom line in view; scroll up to read back, and `↓` goes to the bottom again. `Pause` stops the refresh while you read. `Fit width` is on by default. It scales the terminal to the phone and prevents sideways scrolling. Turn it off to pan, or tap `A+` to zoom and turn it off. Secrets are removed, as on every screen; a line that held one shows without colors. The page only shows the screen; it types nothing. A topic has one live screen page, so all its buttons open the same page.
- `📁 Project`, from the keyboard: one page with `Files`, `Changes`, and session-bound `Config` tabs. Config choices need an explicit Save; after the change is queued, the Mini App closes. Pages opened from a keyboard action have a `Close` button at the upper left; it closes the Mini App rather than navigating to the control panel.
- `📂 Browse files`, from `/files`: the agent's folder as a tree, read-only. Tap a folder to open or close it in place, and a file to read it; `‹ Files` or Telegram's back button goes back to the tree as you left it. `Collapse all` closes every folder. `Expand loaded` reopens folders already loaded without fetching new ones. `Reload` reads the tree again and restores open folders. Markdown files are rendered, including Mermaid diagrams; other text is shown as it is, with secrets removed, and pictures (PNG, JPEG, GIF, WebP up to 4 MB) are shown. HTML files render in a sandboxed, script-disabled preview. When the Mini App is reached through Tailscale Serve and your Tailscale login is known or listed in `tailnet_users`, **Open in browser** appears beside **‹ Files** for HTML, video, and PDF files. HTML opens in a separate browser tab. Video files (MP4, M4V, MOV, WebM, OGV, MPEG, and 3GP) also preview inline with native playback controls and can be opened in the browser. PDFs are not embedded in the Mini App; they open separately as `application/pdf`. PDF and video streaming support byte ranges for seeking. These read-only routes check the Tailscale identity and page-bound folder again; they do not use the Mini App key. HTML has a strict CSP that disables scripts, network requests, forms, frames, and top-level navigation. Relative file links and file paths in Markdown are tappable and open in an in-app preview; this works in whole answers, Annotate answers, and Markdown previews. Of a long text file, the first 512 KB are shown; a binary file shows only its size. The browser never leaves the agent's folder: a path with `..` stays inside it, and a link that points out of it does not open. It hides `.git`, files that git ignores (such as `.env` and `node_modules`), and files with names of keys and credentials (`.env*`, `*.pem`, `*.key`, `id_rsa*`, `credentials.json`, and the like, in any case; `.env.example` is shown). In a folder that is not a git repository, it also hides every name that starts with a dot. A link to a hidden file does not open either. One exception: a file explicitly offered for preview in an agent answer may open even if Git ignores it. This applies only to that exact regular file, not its folder or other ignored files, and the normal folder, secret-name, symlink, and redaction checks still apply. A folder shows at most 2000 entries. Listings inspect at most 4096 raw names; larger folders show a bounded subset with a warning that entries may be omitted.
- `🔖 Bookmarks`, from the keyboard or `/bookmarks`: one global page of saved messages from the main chat and every topic. Filter by source topic; tap an entry for the full saved text. Its detail view can remove only the saved copy after confirmation; the original Telegram message stays. The URL records the selected bookmark ID, so refreshing reopens that detail; **Back to bookmarks** clears the ID. When your owner Tailscale login is known or listed in `tailnet_users`, **Open in browser** opens the same page outside Telegram. The snapshot stays after its topic is detached, closed, or deleted until you remove it. See [Bookmarks](#bookmarks).
- `📝 View changes`, from `/changes`: the changes of the agent's git repository. Three tabs pick what to compare: `Uncommitted` (since the last commit), `This branch` (since the branch left the main branch), and `Last turn`. A tab without anything to compare is dimmed, and tapping it says why. The view opens on the first tab that has changes. The changed files show as a tree with status labels: `Modified`, `Added`, `Deleted`, `Untracked`, `Type changed`, or `Conflict`. Tap a file for its diff, with the old and the new line numbers. `‹` and `›` go to the previous or next file, and `Wrap` wraps long lines. The view reads git each time it opens, so it shows the changes as they are now. It hides what the file browser hides: ignored files are not listed, and a file with the name of a key or credential is listed with 🔒 but its changes are not shown. Secrets are removed from every diff. A list shows at most 2000 files, and a diff at most 1 MB. Pictures that changed are shown as they are now.

- `✍️ Annotate`, from the button under the message box: the agent's answers, to add notes to and send back ([Annotate](#annotate)).
- `🧩 Templates`, from the button under the message box: create reusable messages shared across your devices, then send one to the agent in that topic. The list uses compact rows; `＋` at the top opens the new-template editor. See [Templates](#templates).
- `🎛 Open control panel`, from `/rt`: the agents and their topics, with actions on them, and a folder explorer to start a new agent ([`/rt`](#rt-control-panel)). The control panel acts: it opens and unlinks topics, renames agents (topic, pane, and tab), and starts agents. It never types into a pane. There is one control panel page.

A table on a page scrolls sideways in its own box, and the page stays still. A column is as wide as its text, up to about 18 em; longer text wraps at words.

Every page has a bar at the top. `A−` and `A+` make the text smaller or bigger, and the percentage between them sets it back to 100%. ☀/🌙 switches between light and dark. In Telegram, the page follows Telegram's theme until you choose one; in a browser, it follows the system preference. Tapping back to that default follows it again. The page keeps explicit choices on this device. Fixed footers and sheets respect Telegram's safe area, including the home-indicator area. Annotate's Review bar and bottom sheets leave extra room when Telegram reports no inset.

The Telegram Mini App needs an HTTPS address that reaches this Mac. rex-tg answers only inside your tailnet, so the phone must run Tailscale too. The Telegram Mini App is off until `url` is set; the local Board remains available through `rex-tg open` on a loopback listener. With Tailscale:

1. Serve rex-tg's port to your tailnet: `tailscale serve --bg --https=8443 http://127.0.0.1:8770`. `--bg` keeps it running after the command ends. HTTPS certificates must be on for your tailnet (admin console). `tailscale serve status` shows its address, marked `(tailnet only)`. Do not use `tailscale funnel`: it makes the address public, and rex-tg refuses those requests.
2. Put the address in the config. Its port must be the port of `serve`, and the target of `serve` must be the `listen` address:

```toml
[miniapp]
url = "https://<your-mac>.<tailnet>.ts.net:8443"   # https:// only. Empty disables the Telegram Mini App.
listen = "127.0.0.1:8770"                           # the local target of tailscale serve; keep it on 127.0.0.1
tailnet_only = true                                 # answer only requests from your tailnet
# tailnet_users = ["you@example.com"]             # who may use the buttons' key; empty: rex-tg learns your login
answer_preview = 3000                               # longer answers open in the Mini App; split-prone answers use a page too
files = true                                        # /files: browse the agent's folder
changes = true                                      # /changes: what changed in the agent's repository
```

Restart rex-tg with `launchctl kickstart -k gui/$(id -u)/local.rex-tg`. Then check the log: `mini app: serving` means the server runs. Send a long answer and tap `📄 Whole answer` to test it.

File and folder reads share a limit of eight outstanding reads. A read waiting for macOS permission keeps its slot, even after the page times out. Further reads ask you to try again shortly.

Who may open a page:

- **Local Board.** `rex-tg open` calls the bootstrap route over loopback. The one-use ticket is in the URL fragment (not sent in the HTTP request); the page clears it before exchanging it for an eight-hour HttpOnly session cookie. Local Board data and actions require the cookie and a direct loopback request; write requests must also have the same origin. Local software running as your Mac user is in the trust boundary.
- **Only your tailnet.** With `tailnet_only = true` (the default), rex-tg answers a request only when `tailscale serve` brought it from a device of your tailnet. Tailscale marks such a request with the `Tailscale-User-Login` header, which it sets itself and removes when a client sends it. A request through Funnel has no such header and is refused, the page shell too. A tagged device has no user, so it cannot open the Mini App.
- **Only you.** A page request carries the Mini App's init data, which Telegram signs for the account that opened it. rex-tg checks the signature with a key made from the bot token. It refuses a signature that is more than 24 hours old, or one that is not the owner's.
- **Or the buttons' key, from your own Tailscale account.** A page opened from a button under the message box has no init data; it carries the buttons' key instead ([Buttons](#buttons-under-the-message-box)). The key works only from your own Tailscale logins, so in a shared tailnet another person's device cannot use it. rex-tg learns your login from a page that you open from a chat button (Telegram signs those), and, before it knows any, from the key's first use. `/rekey` forgets the learned logins. To name them yourself, set `tailnet_users = ["you@example.com"]` (the login that `tailscale status` shows, in any case); then only those work. In a tailnet that you share with other people, set `tailnet_users` before you turn on the Mini App or upgrade to 0.4.1: until rex-tg knows a login, the first device that uses the key is trusted. The key can read everything the pages show: the agents and topics, the live screens, the agents' folders and files, the changes, the answers, and the folders of your home folder in the folder explorer. It can also authorize validated control-panel actions; each action is claimed once, and `/rekey` revokes the key. It cannot pause or unpause typing. Annotate sends are allowed only from the page-bound topic/session and require your verified Tailscale login. Telegram sees the key, because it is in the buttons' addresses. Run `/rekey` if you think the key leaked.
- **External pages use Tailscale identity, not a key or Telegram init data in the URL.** Bookmarks open through `/external/bookmarks`; Whole answers open through `/external/answer?id=…`. Both work only with `tailnet_only = true` and a login rex-tg has learned from normal Mini App authentication (a signed page or the first use of the buttons' key) or that you listed in `tailnet_users`. `/rekey` clears learned logins; open a Mini App page again to teach the current login. External mode can list, read, and delete saved copies, but its markers are limited to the Bookmarks page/list/detail/delete APIs or `GET /api/page` for an `answer` page. Whole answer mode hides Annotate actions. External shells do not load Telegram's WebApp SDK.
- **External file previews use Tailscale identity, not a key or Telegram init data in the URL.** Their separate-browser route works only with `tailnet_only = true` and a login that rex-tg has learned from normal Mini App authentication (a signed page or the first use of the buttons' key) or that you listed in `tailnet_users`. `/rekey` clears learned logins; open a Mini App page again to teach the current login. The route only serves supported HTML, video, and PDF files under the folder bound to that page. Video and PDF files stream with byte-range support; hidden paths, ignored files (except the exact regular file explicitly offered by an answer), and symlinks are refused.
- **Only through Tailscale on this Mac.** With `tailnet_only`, `listen` must be `127.0.0.1` or `[::1]`: another address would let devices on your network reach the server directly and fake Tailscale's header. rex-tg then keeps the Mini App off, and the log and `rex-tg doctor` say why.
- A refused request is logged as `mini app: refused requests`, with the reason, at most once a minute. A phone outside the tailnet gets a page that says "Turn on Tailscale".

`rex-tg doctor` checks the Mini App from end to end: the config, that `tailscale serve` sends the address to rex-tg and that Funnel is off for it, and a live request to the page. It only reads Tailscale's setup; it never changes it.

To turn the Telegram Mini App off, set `url = ""`, restart rex-tg, and run `tailscale serve --https=8443 off`. The daemon keeps the loopback-only Board available while it runs; use `rex-tg open` to open it.

Upgrading from a setup with `tailscale funnel`: since the buttons carry a key, rex-tg refuses Funnel requests by default. Move the port to `serve`: `tailscale funnel --https=8443 off`, then `tailscale serve --bg --https=8443 http://127.0.0.1:8770`. The address stays the same. Turn on Tailscale on the phone. At the start, the log says `mini app: answers only requests from your tailnet`. Disabling `tailnet_only` removes the tailnet restriction. Anyone who obtains a current keyboard key can then read pages and run validated control-panel actions from outside the tailnet. Do not use that setting as a public-sharing feature.

Answers are kept for 30 days, changes for 14, live screens, file browsers, changes views and the control panel for 7 days after the last `/screen`, `/files`, `/changes` or `/rt` that sent their button, and at most 500 pages in all. When the Telegram Mini App is off, answers come whole in the chat.

### Tables and Markdown styling

A code block with a line longer than 80 characters does not fit a phone. It stays in the message as a short preview (3 lines), and the whole block comes right after as a file, such as `code-1.go` (named by the block's language, else `.txt`). Tap it to open or copy it.

A table that is wider than a phone (more than 40 characters) becomes a list: one block per row, with the first cell in bold and `Column: value` for the others. A narrower table stays a monospace grid.

Final answers, summaries, and other Markdown messages use the same Telegram HTML renderer. This keeps text styling consistent across message types instead of using Telegram's separate rich-message rendering. The legacy `[display] rich_messages` setting is ignored but accepted so existing config files still load. Tables use the layouts described above. An answer longer than 16000 characters comes as a `.md` file. With the Mini App set up, an answer longer than `answer_preview` shows its start instead; an answer that would split into multiple messages also uses a Whole answer page instead of chat chunks (see [Mini App](#mini-app)).

## Voice notes

Voice-note transcription is on by default and runs locally through FFmpeg and Hex. rex-tg converts each downloaded voice/audio file to mono 16 kHz PCM WAV before calling `hex transcribe`; the temporary WAV is capped at 128 MiB, and longer audio gets a request for a shorter clip. Audio does not go to a cloud speech service. If Hex or FFmpeg is missing, Labs › Transcribe files is off, or the model is unavailable, rex-tg asks whether to set it up. **Yes** checks for Hex, FFmpeg, and Homebrew; installs the Hex cask and `ffmpeg` formula only when needed; starts Hex if needed; enables the Lab; and prepares Hex's selected speech model. **No** skips setup. **Read the action items** lists what Yes will do. Nothing is installed or enabled before you choose Yes.

If Hex is already installed, setup skips the app installation. FFmpeg is also installed only if missing. If Hex is not running, rex-tg starts it before enabling file transcription and installing the model. rex-tg waits until Hex reports that the model is ready before it says setup is complete. Then send a new voice note to test transcription. Hex chooses its selected model by default. `hex model list` shows models; `hex model install <id>` downloads and selects one, while `hex model use <id>` selects an installed model. `hex transcribe <wav-file> --model <id>` can override the model for one command. The optional `voice.language` setting is passed to Hex and must be supported by its selected model. Legacy `voice.whisper_cli` and `voice.model` keys are accepted but ignored so older config files still load; remove them.

The bot replies with 🎤 and the transcript, then queues the text for the agent like a normal message. A restart that interrupts a transcription asks you to send the voice note again; it never types the audio twice.

```toml
[voice]
enable_stt = true                       # Turn local voice-note transcription on.
auto_process_stt = true                 # Transcribe new voice notes automatically.
disable_stt = false                     # Turn transcription off after Hex is installed.
hex_cli = ""                            # Hex CLI path; empty discovers it automatically.
language = ""                           # Optional language supported by Hex's selected model.
```

`auto_process_stt = false` leaves new voice notes untranscribed and tells you automatic transcription is paused. `disable_stt = true` takes effect when Hex is installed; if Hex is not installed yet, the setup offer still appears. `enable_stt = false` turns off transcription and setup.

## Run, stop, and update

`rex-tg install` starts a per-user launchd service. It starts at login; you do not need to keep a terminal open. Keep the Mac awake and Rex running to use the bridge. rex-tg cannot start Rex or wake the Mac.

| Task | Command on the Mac |
| --- | --- |
| Restart after changing config | `launchctl kickstart -k gui/$(id -u)/local.rex-tg` |
| Stop the background service | `launchctl bootout gui/$(id -u)/local.rex-tg` |
| Load the background service again | `rex-tg install` |
| Open the local Agent Board | `rex-tg open` |
| Link this pane's agent session to a topic | `rex-tg attach` (in the agent's Rex pane) |
| Check topic state | `rex-tg status` (add `--all` for closed topics) |
| Remove the integrations | See [Uninstall](#uninstall). |

Restarting interrupts any in-flight work in the bridge. If a prompt may have been pasted, check the pane rather than sending it again.

**Foreground mode.** On a fresh setup, run `rex-tg install --no-load` to install the integrations without loading the launchd job. If the job is already running, stop it first. Run `rex-tg daemon --log-stderr` and keep that terminal open. Press `Ctrl+C` to stop it. Do not run two pollers for the same bot token.

**Updates.** For Homebrew, run `brew update && brew upgrade rex-tg`. For source builds, run `git pull --ff-only && mise exec -- make install` from the checkout. The launchd service notices a binary replacement and restarts when safe, usually within about a minute. From v0.6.47, the running daemon refreshes its launchd registration so macOS checks the new executable. When upgrading from an older version, the old restart behavior still applies for that update. Restart a foreground daemon yourself. If the [release notes](https://github.com/arrokh/rex-tg/releases) mention integration or skill changes, run `rex-tg install` again and restart your agents. Use `--no-load` if you want to keep using foreground mode.

## Logs

- `rex-tg status` reads only the database. It counts live, offline, and closed topics, reports an active Telegram send hold and its expiry, but hides closed-topic details by default. Use `rex-tg status --all` to show them.
- The daemon log `~/.local/state/rex-tg/logs/rex-tg.log` has one JSON object per line. It rotates at 10 MB and keeps 3 old copies.
- launchd writes `launchd.out.log` and `launchd.err.log` to the same folder.
- Watch the log: `tail -f ~/.local/state/rex-tg/logs/rex-tg.log`. Filter agent and topic work with `rg 'agent process detected|agent lifecycle|new agent wait|panel action|topic open|Telegram operation|Telegram rate limit' ~/.local/state/rex-tg/logs/rex-tg.log`. Topic-operation events record the source, result, API code, retry wait, and whether rex-tg refused a call during a saved hold. They do not record message text, Telegram chat/message IDs, or raw API descriptions.

## Uninstall

`rex-tg uninstall` removes the Claude Code and Codex hook entries, the pi extension, the agent skills, and the launchd job. It keeps the database, the file backups, and the token. The Claude skill is removed when its hooks are gone. The shared Codex/Pi skill stays while either integration remains.

- `--only pi`, `--only claude`, or `--only codex` removes that agent's parts. The shared skill stays if another Codex/Pi integration remains. The launchd job stays.
- `--keep-launchd` keeps the launchd job.
- `--force` removes Codex entries even when that moves the trust of other Codex hooks.

**Codex trust rule.** Codex trusts each hook by its position in the list. If another Codex hook comes after a rex-tg entry, removing the rex-tg entry moves that hook, and Codex stops trusting it. So uninstall does not remove such Codex entries. It names them instead. To remove them anyway:

```sh
rex-tg uninstall --only codex --force
```

Then start Codex and trust the moved entries again.

To delete the token: `security delete-generic-password -s rex-tg -a bot-token`. To delete the database and logs: remove `~/.local/state/rex-tg`.

## Troubleshooting

| Problem | What to do |
| --- | --- |
| Threaded Mode is off | In @BotFather, choose your bot, then turn on Bot Settings > Threaded Mode. Check with `rex-tg doctor`. |
| Codex does not trust the hooks | Start Codex once, and trust the new rex-tg entries. |
| Rex is not running | rex-tg cannot read or type into panes. It retries every 10 seconds and never starts Rex. Start Rex. The default searches the version-managed app-support install, `/Applications/Rex.app`, and the older Rex Beta app. If `doctor` still cannot find the Rex CLI, set `[rex] cli` to its executable path. |
| No owner is paired | Run `rex-tg pair`, then send `/start <code>` to the bot. |
| "waiting for session" | rex-tg has found the agent process but has not resolved its session file. It learns the file at the agent's next prompt or turn end. Until then, no topic is created. |
| Telegram reports that a topic was deleted | rex-tg confirms deletion with a separate topic edit, detaches the local link, and does not make a replacement topic. The linked Rex pane stays open because Rex's close command has no atomic guard for the expected pane occupant (compatibility blocker). |
| The daemon does not restart after an upgrade | Run `launchctl print gui/$(id -u)/local.rex-tg`. If it is running, do not restart it again. If the job is missing, run `rex-tg install`. If the stopped job reports `OS_REASON_CODESIGNING`, verify the installed binary with `codesign --verify "$(command -v rex-tg)"` first. If verification fails, reinstall from a trusted source. If it passes, run `launchctl bootout gui/$(id -u)/local.rex-tg` and then `launchctl bootstrap gui/$(id -u) "$HOME/Library/LaunchAgents/local.rex-tg.plist"`. The helper reports errors to `~/.local/state/rex-tg/logs/launchd.err.log`. |
| A new session started directly from a Rex terminal has no Telegram topic | A session started after rex-tg starts should open a topic once its session resolves. Sessions already running at daemon startup, and known unlinked sessions, stay manual; open them from `/agents`. If a new session remains unlinked, check the agent lifecycle logs, then open it from `/agents`. If Open is waiting during a Telegram hold, it retries while the daemon stays up; after a restart, open it again from `/agents`. |
| "This topic is not linked" | Use `/attach` in this topic to select an unattached Rex session, or `/agents` to open it in a new topic. |
| "Checking whether it arrived" | Telegram did not confirm a reply. rex-tg checks the chat's message numbers. A reply that never arrived is sent again by itself. |
| "may not have arrived" | The message may already be in the chat. Check before using `🔁 Send again` or `/resend`. A single message has no part number; a split message shows the affected part. An uncertain bot notification, such as a keyboard refresh, does not produce a resend warning. Use `/help` if you need to restore the keyboard. |
| "may be in the input box without Enter" | The daemon stopped between the paste and Enter. Check the pane with `/screen`. rex-tg does not type the text again. |
| `/new`: "exited with code 127" | The shell did not find the agent. Set its full path, for example `[agents.codex] launch = ["/opt/homebrew/bin/codex"]`. |
| `/new`: "has not reported its session yet" | The agent may wait for something on its screen, such as a login. The message shows the screen. Deal with it on the Mac, then open the agent with `/agents`. |
| `/new`: "did not react to a key" | The startup question did not move its cursor. Answer it on the Mac. |
| Mini App says "This action is still running" | Rex has not returned the start result within the wait. It does not confirm a pane or agent yet. Tap again to check; the same action ID will not start it twice. If the temporary row later says "Not seen yet", rex-tg has a pane ID but has not matched a recognized agent in its registry. Check `agent process detected` and `agent lifecycle` in the log. |
| Telegram returns 409 Conflict | Another program uses the same bot token. Only one daemon may poll Telegram. |
| Mini App page does not open | Turn on Tailscale on the phone: the Mini App answers only inside your tailnet ("The Mini App opens only inside your tailnet"). Check that `[miniapp] url` is the `https://` address of `tailscale serve`, with its port, and that it runs (`tailscale serve status`). `mini app: serving` in the log means the server runs. See [Mini App](#mini-app). |
| A button's page says "This button is old" | The buttons' key changed (`/rekey`). Send `/help` in the topic for new buttons. |
| A button's page says "only on your own Tailscale account" | The key works only from your Tailscale logins. Open it on your own phone. If you changed Tailscale accounts, send `/rekey`, then tap a button: rex-tg learns the new login. Or set `[miniapp] tailnet_users`. |
| "✍️ Not sent: … another session" or "… came from this topic" | Annotate sends notes only to the session it showed, from its own topic. Open ✍️ Annotate again in the topic you are in. If a button opens another topic, send `/help` there for that topic's buttons. |
| The log says `mini app: off` | The Mini App's settings are not safe (for example `listen` is not `127.0.0.1` while `tailnet_only` is on). `rex-tg doctor` shows the reason and the fix. |
| The folder explorer or `📂 Browse files` says "The Mac did not let rex-tg read this folder in time" | macOS asks before a program reads Desktop, Documents, Downloads, iCloud Drive, or a network volume. The question shows on the Mac, as "rex-tg would like to access files in your Documents folder". Click Allow, then tap `Reload` in the file browser or `Try again` in the folder explorer. Until someone answers, the read waits, so the page stops waiting after 8 seconds and says so. Don't Allow keeps the folder closed to rex-tg. Change it later in System Settings > Privacy & Security > Files and Folders. rex-tg is not signed with a fixed identity, so macOS may ask again after an upgrade. |
| The log says `mini app: listen` | The `[miniapp] listen` address is in use or not valid. The buttons still show, but their pages do not open. Set `listen`, then restart rex-tg. |
| Telegram says the bot was blocked | Unblock the bot in Telegram. |
| Telegram holds messages or topic operations | Telegram may have asked rex-tg to wait (429 Too Many Requests). The log says `Telegram rate limit` with the source, method, and wait. `Telegram requests` counts HTTP attempts by source and method, not confirmed deliveries. The total splits into initial attempts, marked retries and fallback requests. Local refusals during the wait do not count. A wait of 5 minutes or more blocks chat-writing methods, including topic creation and edits. `/status` shows the hold expiry. Held messages resume when it ends. An in-memory topic-open call also retries if the daemon stays up; after a restart, open the agent again from `/agents`. A restart does not end the hold. A shorter wait pauses sending. After either wait, sending resumes one request at a time before the burst budget refills. Progress updates and reactions can stop after six failed attempts. This does not discard queued answers. |
| `doctor` reports unknown line types | The agent changed its transcript format. rex-tg ignores those lines. The adapter may need an update. Once a rex-tg update knows a type, doctor stops reporting it. |
| "Not sent: the pane now runs ..." | The agent no longer runs in the pane. Start it again, or open another agent with `/agents`. |

### Slow or unreliable network

Some networks drop the route to Telegram for a minute or two, again and again. Replies then come late, in bursts.

- Telegram returns a long poll as soon as an update arrives. The wait is not a delay between messages. If a proxy cuts idle requests short, reduce `[telegram] long_poll` (for example, to `"25s"`) and restart. A longer wait can delay the check of an unconfirmed delivery: rex-tg needs a completed poll that started after its check message.
- rex-tg notices a dead connection in about 15 seconds. Polling and startup checks retry after 0.5 seconds, doubling up to one minute during a prolonged outage. On macOS, a stable change in local network interfaces or addresses can wake a network retry early. It never shortens a Telegram wait.
- The log has one warning when a break starts, and one "Telegram reachable again" line when it ends.
- `turn diagnostics` reports a transcript completion (final, error or interruption), generated answer parts, requested progress actions, tool categories and durations when known. These are local counts, not Telegram delivery receipts or HTTP totals. They exclude message text and identifiers. A restart can lose partial counts. A late reply does not revise an earlier interruption record.
- `Agents board redraws` groups automatic redraw decisions (updated, unchanged, obsolete, suppressed by retry policy, failed) every five minutes and on shutdown. A local comparison is not an API call.
- If the breaks keep coming, send Telegram through a proxy or VPN: set `[telegram] proxy`, such as `"socks5h://127.0.0.1:40000"`. It takes an `http`, `https`, `socks5`, or `socks5h` URL. The log shows only the scheme and host, never a password.
- With `proxy` set, rex-tg also uses the direct route when the proxy stops working. This is `[telegram] fallback`, on by default. If a request never left the machine, rex-tg tries the other route once. A Telegram response makes that route preferred. If both fail, the preference stays unchanged. A request with an unknown outcome is never sent again on the other route. The log has one line `Telegram route: direct` or `Telegram route: proxy` for each switch. Set `fallback = false` to keep the proxy only.
- When `proxy` is empty, rex-tg uses `HTTPS_PROXY` or `ALL_PROXY` from the daemon's environment. There is no fallback then.

## Privacy

- Replies pass through Telegram's servers. Bot chats are not end-to-end encrypted.
- rex-tg removes common secret formats before it sends text: API keys, GitHub and AWS keys, Slack tokens, private key blocks, JWTs, Telegram bot tokens, and Bearer tokens. This is best effort.
- The database keeps message text. Housekeeping removes sent/skipped outbox rows older than 30 days, inbound/alert rows older than 30 days, and outbox rows for topics closed more than 30 days ago. Pending, failed, and unknown outbox rows of an open topic can remain longer. Upload files older than seven days are cleaned separately. None of this deletes Telegram's copies.
- Only you can read the state folder and the spool folder.
- Before ordinary typing, rex-tg checks the owner, live topic/session/pane binding, expected process, pause, readiness, and prompt state. `/force` bypasses readiness and prompt waiting, not owner, target, process, or pause checks.
- rex-tg makes outgoing connections to Telegram and to Rex, and never starts a Rex server. Its one listening port serves the loopback-only local Board even when `[miniapp] url` is empty; configuring a safe URL also enables the Telegram Mini App (see [Mini App](#mini-app)).
