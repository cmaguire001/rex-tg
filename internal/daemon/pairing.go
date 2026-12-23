package daemon

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"rex-tg/internal/inbound"
	"rex-tg/internal/sender"
	"rex-tg/internal/store"
	"rex-tg/internal/telegram"
)

const (
	// ownerEpochKV counts pairing changes: unpair and each successful
	// pairing move it, in the same transaction as the owner change.
	// A daemon caches the epoch it authorized under, so a same-account
	// re-pair does not revive a stale daemon's authorization.
	ownerEpochKV = "owner_epoch"
	pairingTTL   = 10 * time.Minute
	// pairingMaxAttempts is how many wrong codes lock one sender.
	pairingMaxAttempts = 5
	// pairingMaxTotal is how many wrong codes from all senders lock pairing for
	// everyone, until a new code is made. It keeps mass guessing bounded.
	pairingMaxTotal = 200
	// pairingSenders holds the wrong-code count of each sender, as JSON.
	pairingSenders = "pairing_senders"
	// pairingAlphabet has no look-alike characters (0/O, 1/I/L).
	pairingAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
)

// pairingKeys are the kv keys of a live pairing code.
var pairingKeys = []string{"pairing_code_hash", "pairing_expires_at", "pairing_attempts", pairingSenders}

// Unpair revokes the paired owner, for `rex-tg unpair` on the Mac. It
// clears the owner and any pairing state, forgets the learned Mini App
// logins, clears legacy scheduled messages, ends every live inbound row,
// queued or typing (input from before unpair must not type afterwards,
// not even if the same account pairs again once secured), and makes a new
// keyboard-button key (the old buttons, which live in the old owner's
// chat, stop working, and their key cannot teach a new login), all in one
// transaction. It reports whether an owner was paired.
// A running daemon keeps the old owner in memory, so the caller must
// restart it for the revocation to take effect at once.
func Unpair(ctx context.Context, st *store.Store) (bool, error) {
	owner, ok, err := st.Get(ctx, "owner_user_id")
	if err != nil {
		return false, fmt.Errorf("daemon: read the owner: %w", err)
	}
	chat, chatOK, err := st.Get(ctx, "owner_chat_id")
	if err != nil {
		return false, fmt.Errorf("daemon: read the owner chat: %w", err)
	}
	gen, _, err := st.Get(ctx, kbGenKV)
	if err != nil {
		return false, fmt.Errorf("daemon: read the key generation: %w", err)
	}
	// initKeyboard treats a missing generation as 1. A corrupt value also
	// lands on 2, which is harmless: the key itself rotates below, and the
	// generation only labels the keyboard version.
	nextGen := 2
	if n, err := strconv.Atoi(gen); err == nil && n >= 1 {
		nextGen = n + 1
	}
	// Legacy /at schedules are the old owner's queued input; clear them in
	// the same transaction so they cannot fire for a later owner. New
	// schedules cannot be created (the command is retired), so listing the
	// keys before the transaction cannot miss a fresh one.
	schedKeys, err := st.KeysWithPrefix(ctx, schedPrefix)
	if err != nil {
		return false, fmt.Errorf("daemon: list schedules: %w", err)
	}
	deleteKeys := append([]string{"owner_user_id", "owner_chat_id", miniLoginsKey, keyboardKey}, pairingKeys...)
	deleteKeys = append(deleteKeys, schedKeys...)
	if err := st.UpdateKVAndRefuseLiveInput(ctx, map[string]string{
		kbKeyKV: newKey(),
		kbGenKV: strconv.Itoa(nextGen),
	}, deleteKeys, "unpaired", ownerEpochKV); err != nil {
		return false, fmt.Errorf("daemon: unpair: %w", err)
	}
	return (ok && owner != "") || (chatOK && chat != ""), nil
}

// nextEpoch is the epoch after the stored one. A missing or corrupt
// value lands on 1, which no daemon that cached the corrupt value as 0
// matches.
func nextEpoch(stored string) int64 {
	n, err := strconv.ParseInt(stored, 10, 64)
	if err != nil || n < 0 {
		return 1
	}
	return n + 1
}

// ownerCheck re-reads the paired owner from the store and requires it
// to be exactly the owner and pairing epoch this daemon authorized
// under. Unpair clears the owner and moves the epoch in its
// transaction, so a live command that arrived before unpair, or one
// arriving while the old daemon still holds the old owner in memory,
// fails here instead of dispatching in the commit-to-restart window.
// A same-account re-pair moves the epoch again, so it does not revive
// this daemon's stale authorization. A read error fails closed.
func (d *daemon) ownerCheck(ctx context.Context) error {
	if d.st == nil {
		return errRetryBefore
	}
	if d.ownerUser == 0 || d.ownerChat == 0 {
		return errRevokedBefore
	}
	kv, err := d.st.GetMany(ctx, "owner_user_id", "owner_chat_id", ownerEpochKV)
	if err != nil {
		return errRetryBefore
	}
	user, _ := strconv.ParseInt(kv["owner_user_id"], 10, 64)
	chat, _ := strconv.ParseInt(kv["owner_chat_id"], 10, 64)
	epoch, _ := strconv.ParseInt(kv[ownerEpochKV], 10, 64)
	if user != d.ownerUser || chat != d.ownerChat || epoch != d.ownerEpoch.Load() {
		return errRevokedBefore
	}
	return nil
}

// NewPairingCode creates a one-time pairing code, stores its hash with a
// 10-minute expiry, and returns the code for `rex-tg login` to print.
func NewPairingCode(ctx context.Context, st *store.Store, now time.Time) (string, error) {
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("daemon: pairing code: %w", err)
	}
	code := make([]byte, 0, 9)
	for i, b := range raw {
		if i == 4 {
			code = append(code, '-')
		}
		code = append(code, pairingAlphabet[int(b)%len(pairingAlphabet)])
	}
	c := string(code)
	// One transaction: a half-saved code (new hash, old expiry or counts)
	// must never be the state a crash leaves behind.
	if err := st.UpdateKV(ctx, map[string]string{
		"pairing_code_hash":  codeHash(c),
		"pairing_expires_at": strconv.FormatInt(now.Add(pairingTTL).UnixMilli(), 10),
		"pairing_attempts":   "0",
	}, []string{pairingSenders}); err != nil {
		return "", fmt.Errorf("daemon: save pairing code: %w", err)
	}
	return c, nil
}

// codeHash hashes a code after the spelling is normalized (case, dashes,
// spaces).
func codeHash(code string) string {
	code = strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(code))
	sum := sha256.Sum256([]byte(code))
	return hex.EncodeToString(sum[:])
}

// tryPair handles a message before the bot has an owner. Only `/start <code>`
// does anything. A wrong code gets no answer, as design section 11 says
// ("Until then, the bot answers nobody").
func (d *daemon) tryPair(m *telegram.Message) {
	if m.From == nil || m.Chat.ID != m.From.ID {
		return
	}
	r := inbound.RouteText(m.Text, false, d.botUser)
	if r.Kind != inbound.RouteCommand || r.Command != "start" || r.Args == "" {
		return
	}
	ctx := d.ctx
	want, ok, err := d.st.Get(ctx, "pairing_code_hash")
	if err != nil || !ok || want == "" {
		return
	}
	// Wrong codes are counted per sender, so a stranger cannot lock the owner
	// out. A global cap bounds mass guessing.
	total := d.kvInt("pairing_attempts")
	senders := d.pairingSenderCounts()
	from := strconv.FormatInt(m.From.ID, 10)
	if total >= pairingMaxTotal || senders[from] >= pairingMaxAttempts {
		d.log.Warn("pairing is locked; run rex-tg pair again", "from", m.From.ID)
		return
	}
	got := codeHash(r.Args)
	if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
		senders[from]++
		set := map[string]string{"pairing_attempts": strconv.FormatInt(total+1, 10)}
		if b, err := json.Marshal(senders); err == nil {
			set[pairingSenders] = string(b)
		} else {
			d.log.Error("marshal pairing senders", "err", err)
		}
		// Conditional on the code still being live, so a wrong code that
		// raced `rex-tg unpair` cannot resurrect the attempt counts.
		if _, err := d.st.UpdateKVIf(ctx, "pairing_code_hash", want, set, nil); err != nil {
			d.log.Error("save pairing attempts", "err", err)
		}
		d.log.Warn("wrong pairing code", "from", m.From.ID, "attempts", senders[from], "total", total+1)
		return
	}
	// The code is right, so the sender is the owner: an expired code gets an
	// answer, in the topic the code was sent from (Threaded Mode puts every
	// message in a topic). A wrong code still gets no answer.
	if exp := d.kvInt("pairing_expires_at"); exp == 0 || d.now().UnixMilli() > exp {
		d.log.Warn("pairing code expired", "from", m.From.ID)
		d.say(m.Chat.ID, m.MessageThreadID, "⌛ This pairing code has expired. Run <code>rex-tg pair</code> on your Mac for a new one.", nil)
		return
	}
	// One transaction: the owner and the spent code change together, so a
	// crash cannot leave an owner user without its chat (which would reject
	// everyone while doctor reports an owner), or a live code behind a
	// paired owner. On failure nothing is saved and the code stays valid,
	// so sending it again can still pair.
	// Conditional on the code hash still being the one checked above: if
	// `rex-tg unpair` (or a new code) landed in between, this pairing is
	// stale and must not resurrect an owner after the revocation.
	epochText, _, err := d.st.Get(ctx, ownerEpochKV)
	if err != nil {
		d.log.Error("save the owner", "err", err)
		d.say(m.Chat.ID, m.MessageThreadID, "⚠️ The code was right, but rex-tg could not save the pairing. Send the same code again.", nil)
		return
	}
	epoch := nextEpoch(epochText)
	paired, err := d.st.UpdateKVIf(ctx, "pairing_code_hash", want, map[string]string{
		"owner_user_id": strconv.FormatInt(m.From.ID, 10),
		"owner_chat_id": strconv.FormatInt(m.Chat.ID, 10),
		ownerEpochKV:    strconv.FormatInt(epoch, 10),
	}, pairingKeys)
	if err != nil {
		d.log.Error("save the owner", "err", err)
		d.say(m.Chat.ID, m.MessageThreadID, "⚠️ The code was right, but rex-tg could not save the pairing. Send the same code again.", nil)
		return
	}
	if !paired {
		d.log.Warn("pairing code was revoked or replaced while pairing", "from", m.From.ID)
		return
	}
	d.ownerUser, d.ownerChat = m.From.ID, m.Chat.ID
	d.ownerEpoch.Store(epoch)
	d.kb.ownerChat.Store(d.ownerChat)
	d.log.Info("paired", "owner", m.From.ID)
	d.sayKeys(m.Chat.ID, m.MessageThreadID, "✅ Paired. Use /agents to list the agents in your Rex panes. /help lists the commands. "+
		"The buttons under the message box open the panel, the screen, the project, Annotate, Bookmarks, and Templates.")
	d.keyboardShown(ctx)
	owner := m.Chat.ID
	d.spawn(func() {
		err := d.snd.Call(sender.PriorityEdit, func(ctx context.Context, tg *telegram.Client) error {
			return tg.SetMyCommands(ctx, botCommands, &telegram.BotCommandScope{Type: "chat", ChatID: owner})
		})
		if err != nil && d.ctx.Err() == nil {
			d.log.Warn("setMyCommands for the owner's chat", "err", err)
		}
	})
}

// pairingSenderCounts reads the wrong-code count of each sender (Telegram user
// id as text). A missing or broken value means no counts.
func (d *daemon) pairingSenderCounts() map[string]int {
	out := map[string]int{}
	if v, ok, err := d.st.Get(d.ctx, pairingSenders); err == nil && ok && v != "" {
		if json.Unmarshal([]byte(v), &out) != nil || out == nil {
			out = map[string]int{}
		}
	}
	return out
}
