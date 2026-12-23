package daemon_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"rex-tg/internal/daemon"
	"rex-tg/internal/store"
)

func pairingCode(t *testing.T, e *env) string {
	t.Helper()
	var code string
	e.withStore(func(st *store.Store) {
		var err error
		if code, err = daemon.NewPairingCode(context.Background(), st, time.Now()); err != nil {
			t.Fatal(err)
		}
	})
	return code
}

func waitAttempts(e *env, want string) {
	e.t.Helper()
	e.waitFor("wrong codes counted: "+want, func() bool {
		v, _, _ := e.peek().Get(context.Background(), "pairing_attempts")
		return v == want
	})
}

// Five wrong codes from a stranger do not stop the owner from pairing.
func TestPairingStrangerCannotLockOutTheOwner(t *testing.T) {
	e := newEnv(t)
	code := pairingCode(t, e)
	e.start()
	const stranger = 555
	for i := 0; i < 5; i++ {
		e.tg.PushMessage(stranger, 0, stranger, fmt.Sprintf("/start WRONG-%d", i))
	}
	waitAttempts(e, "5")
	e.tg.PushMessage(chatID, 0, ownerID, "/start "+code)
	e.waitText(0, "Paired")
	st := e.peek()
	if v, ok, _ := st.Get(context.Background(), "owner_user_id"); !ok || v != fmt.Sprint(ownerID) {
		t.Fatalf("owner_user_id = %q, %v", v, ok)
	}
	for _, k := range []string{"pairing_code_hash", "pairing_expires_at", "pairing_attempts", "pairing_senders"} {
		if _, ok, _ := st.Get(context.Background(), k); ok {
			t.Errorf("%s is still stored after pairing", k)
		}
	}
}

// A locked sender is refused on the sixth try, even with the right code.
func TestPairingLockedSenderIsRefusedEvenWithTheRightCode(t *testing.T) {
	e := newEnv(t)
	code := pairingCode(t, e)
	e.start()
	const stranger = 555
	for i := 0; i < 5; i++ {
		e.tg.PushMessage(stranger, 0, stranger, fmt.Sprintf("/start WRONG-%d", i))
	}
	waitAttempts(e, "5")
	e.tg.PushMessage(stranger, 0, stranger, "/start "+code)
	e.never("pairing a locked sender", 700*time.Millisecond, func() bool {
		v, ok, _ := e.peek().Get(context.Background(), "owner_user_id")
		return ok && v != "" || len(e.botMessages(0)) > 0
	})
	// The refused try is not counted, and the code is still valid for others.
	waitAttempts(e, "5")
	e.tg.PushMessage(chatID, 0, ownerID, "/start "+code)
	e.waitText(0, "Paired")
}

// After 200 wrong codes from many senders, pairing is locked for everyone.
func TestPairingGlobalCapLocksEveryone(t *testing.T) {
	e := newEnv(t)
	code := pairingCode(t, e)
	e.start()
	for i := 0; i < 200; i++ {
		id := int64(2000 + i)
		e.tg.PushMessage(id, 0, id, "/start WRONG-X")
	}
	waitAttempts(e, "200")
	e.tg.PushMessage(chatID, 0, ownerID, "/start "+code)
	e.never("pairing after the global cap", 700*time.Millisecond, func() bool {
		v, ok, _ := e.peek().Get(context.Background(), "owner_user_id")
		return ok && v != "" || len(e.botMessages(0)) > 0
	})
}

// A new code clears the counts, so a locked sender can try again.
func TestPairingNewCodeClearsCounts(t *testing.T) {
	e := newEnv(t)
	pairingCode(t, e)
	e.start()
	for i := 0; i < 5; i++ {
		e.tg.PushMessage(chatID, 0, ownerID, fmt.Sprintf("/start WRONG-%d", i))
	}
	waitAttempts(e, "5")
	code := pairingCode(t, e) // as `rex-tg pair` does
	if v, _, _ := e.peek().Get(context.Background(), "pairing_senders"); v != "" {
		t.Fatalf("pairing_senders = %q after a new code", v)
	}
	e.tg.PushMessage(chatID, 0, ownerID, "/start "+code)
	e.waitText(0, "Paired")
}

// If saving the owner fails, nothing is stored and the code stays valid,
// so sending the same code again still pairs.
func TestPairingSaveFailureKeepsCodeValid(t *testing.T) {
	e := newEnv(t)
	code := pairingCode(t, e)
	e.start()
	sqliteExec(t, e.cfg.DBPath(), `CREATE TRIGGER refuse_owner BEFORE INSERT ON kv
		WHEN NEW.key = 'owner_user_id' BEGIN SELECT RAISE(ABORT, 'refuse owner'); END`)
	e.tg.PushMessage(chatID, 0, ownerID, "/start "+code)
	e.waitText(0, "could not save the pairing")
	st := e.peek()
	if _, ok, _ := st.Get(context.Background(), "owner_user_id"); ok {
		t.Fatal("owner_user_id stored after the failed save")
	}
	if _, ok, _ := st.Get(context.Background(), "pairing_code_hash"); !ok {
		t.Fatal("pairing code cleared after the failed save")
	}
	sqliteExec(t, e.cfg.DBPath(), "DROP TRIGGER refuse_owner")
	e.tg.PushMessage(chatID, 0, ownerID, "/start "+code)
	e.waitText(0, "Paired")
}

// Unpair clears the owner, the pairing state, and the learned Mini App
// logins, and rotates the keyboard-button key, so the old account's
// buttons stop working and cannot teach a new login.
func TestUnpairClearsOwnerAndLogins(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/rex-tg.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	seed := map[string]string{
		"owner_user_id": "7", "owner_chat_id": "7",
		"pairing_code_hash": "h", "pairing_expires_at": "1",
		"pairing_attempts": "2", "pairing_senders": "{}",
		"mini_logins": `["you@example.com"]`, "reply_keyboard": "9:3:-",
		"kb_key": "old-key", "kb_gen": "3", "bot_username": "keepme",
		"sched:5": `{"thread":1,"at":9999999999,"text":"queued by the old owner"}`,
	}
	for k, v := range seed {
		if err := st.Set(ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}
	was, err := daemon.Unpair(ctx, st)
	if err != nil || !was {
		t.Fatalf("Unpair = %v, %v, want true, nil", was, err)
	}
	for _, k := range []string{"owner_user_id", "owner_chat_id", "pairing_code_hash",
		"pairing_expires_at", "pairing_attempts", "pairing_senders", "mini_logins", "reply_keyboard", "sched:5"} {
		if _, ok, _ := st.Get(ctx, k); ok {
			t.Errorf("%s is still stored after unpair", k)
		}
	}
	if v, ok, _ := st.Get(ctx, "kb_key"); !ok || v == "old-key" || len(v) != 64 {
		t.Errorf("kb_key = %q, %v, want a new 64-character key", v, ok)
	}
	if v, _, _ := st.Get(ctx, "kb_gen"); v != "4" {
		t.Errorf("kb_gen = %q, want 4", v)
	}
	if v, ok, _ := st.Get(ctx, "bot_username"); !ok || v != "keepme" {
		t.Errorf("bot_username = %q, %v, want it kept", v, ok)
	}
	// Unpairing again is a no-op that reports nobody was paired.
	was, err = daemon.Unpair(ctx, st)
	if err != nil || was {
		t.Fatalf("second Unpair = %v, %v, want false, nil", was, err)
	}
}
