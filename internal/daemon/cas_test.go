package daemon

import (
	"context"
	"testing"
)

// A login learned by a request that raced `rex-tg unpair` (which rotated
// kb_key and forgot the logins) must not resurrect mini_logins.
func TestLoginLearningAfterUnpairRotation(t *testing.T) {
	d := storeDaemon(t)
	ctx := context.Background()
	if err := d.st.Set(ctx, kbKeyKV, testButtonsKey); err != nil {
		t.Fatal(err)
	}
	if err := d.st.Set(ctx, "owner_user_id", "42"); err != nil {
		t.Fatal(err)
	}
	if !d.logins.KeyLoginOK(testButtonsKey, "phone@example.com") {
		t.Fatal("first use of the key was refused while paired")
	}
	// Unpair in another process: owner/logins deleted, key rotated. This
	// daemon still holds the old key and owner in memory.
	if _, err := Unpair(ctx, d.st); err != nil {
		t.Fatal(err)
	}
	d.logins.Owner("thief@example.com")
	if _, ok, _ := d.st.Get(ctx, miniLoginsKey); ok {
		t.Fatal("mini_logins resurrected after unpair")
	}
	fresh := &miniLogins{d: d} // after the restart unpair asks for
	if fresh.OwnerLoginOK("phone@example.com") || fresh.OwnerLoginOK("thief@example.com") {
		t.Fatal("learned logins trusted after unpair + restart")
	}
}

// A /rekey that raced unpair must not write a fresh key over the rotated
// one or broadcast it to the old chat.
func TestRekeyAfterUnpairRotation(t *testing.T) {
	d := storeDaemon(t)
	ctx := context.Background()
	if err := d.st.Set(ctx, kbKeyKV, testButtonsKey); err != nil {
		t.Fatal(err)
	}
	if err := d.st.Set(ctx, "owner_user_id", "42"); err != nil {
		t.Fatal(err)
	}
	if _, err := Unpair(ctx, d.st); err != nil {
		t.Fatal(err)
	}
	rotated, _, _ := d.st.Get(ctx, kbKeyKV)
	if d.rekey(ctx) {
		t.Fatal("stale rekey succeeded after unpair")
	}
	if v, _, _ := d.st.Get(ctx, kbKeyKV); v != rotated {
		t.Fatal("stale rekey overwrote the rotated key")
	}
	if d.kb.snap.Load().key != testButtonsKey {
		t.Fatal("stale rekey changed the in-memory key")
	}
}
