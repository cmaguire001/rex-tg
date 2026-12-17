package daemon

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"

	"rex-tg/internal/miniapp"
)

// The buttons' key opens pages on any device that has it. In a shared
// tailnet (a company's, say) other people's devices reach the Mini App too,
// so the key works only from the owner's own Tailscale logins:
//   - [miniapp] tailnet_users names them, or else
//   - rex-tg learns them: a login whose request carried the owner's
//     Telegram signature (a page opened from a chat button), and, while none
//     is known, the login of the first request with the key (the key lives
//     only in the owner's chat).
//
// /rekey forgets the learned logins with the old key.

const miniLoginsKey = "mini_logins" // kv: the learned logins, JSON

// maxMiniLogins caps the learned logins; the newest win.
const maxMiniLogins = 8

// miniLogins is the daemon's miniapp.Logins. Its methods run on HTTP
// goroutines.
type miniLogins struct {
	d      *daemon
	mu     sync.Mutex
	loaded bool
	known  []string
}

var _ miniapp.Logins = (*miniLogins)(nil)

func (l *miniLogins) fixed() []string { return l.d.cfg.MiniApp.TailnetUsers }

// hasLogin tells whether login is in list, without regard to case or the
// spaces around it.
func hasLogin(list []string, login string) bool {
	login = strings.TrimSpace(login)
	return slices.ContainsFunc(list, func(s string) bool { return strings.EqualFold(strings.TrimSpace(s), login) })
}

// load reads the learned logins once (under mu).
func (l *miniLogins) load() {
	if l.loaded {
		return
	}
	l.loaded = true
	if v, ok, err := l.d.st.Get(context.Background(), miniLoginsKey); err == nil && ok {
		_ = json.Unmarshal([]byte(v), &l.known)
	}
}

// add learns a login and keeps the list (under mu). It reports whether
// the login is now known. The write is conditional on the buttons' key
// still being the one this daemon holds: `rex-tg unpair` and /rekey both
// rotate it, so a request that was in flight across either cannot
// resurrect the learned logins they forgot.
func (l *miniLogins) add(login string) bool {
	login = strings.TrimSpace(login)
	if login == "" {
		return false
	}
	if hasLogin(l.known, login) {
		return true
	}
	known := append(append([]string{}, l.known...), login)
	if len(known) > maxMiniLogins {
		known = known[len(known)-maxMiniLogins:]
	}
	b, err := json.Marshal(known)
	if err != nil {
		return false
	}
	snap := l.d.kb.snap.Load()
	if snap == nil {
		return false
	}
	kept, err := l.d.st.UpdateKVIf(context.Background(), kbKeyKV, snap.key,
		map[string]string{miniLoginsKey: string(b)}, nil)
	if err != nil {
		l.d.log.Warn("mini app: keep the login", "err", err)
		return false
	}
	if !kept {
		l.d.log.Warn("mini app: login not learned; the key was rotated")
		return false
	}
	l.known = known
	l.d.log.Info("mini app: learned your Tailscale login for the buttons", "logins", len(l.known))
	return true
}

// Owner learns a login that the owner's Telegram signature vouches for.
func (l *miniLogins) Owner(login string) {
	if login == "" || len(l.fixed()) > 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.load()
	l.add(login)
}

// KeyLoginOK tells whether a request with key may come from login. The key
// is checked again under mu: /rekey stores the new key before it forgets
// the logins (under mu), so an old key cannot teach a login.
// OwnerLoginOK checks the current Tailscale identity without using or learning
// the buttons' key. External browser previews rely on this narrower check.
func (l *miniLogins) OwnerLoginOK(login string) bool {
	if strings.TrimSpace(login) == "" {
		return false
	}
	if f := l.fixed(); len(f) > 0 {
		return hasLogin(f, login)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.load()
	return hasLogin(l.known, login)
}

func (l *miniLogins) KeyLoginOK(key, login string) bool {
	if strings.TrimSpace(login) == "" {
		return false
	}
	if f := l.fixed(); len(f) > 0 {
		return l.d.keyOK(key) && hasLogin(f, login)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.d.keyOK(key) {
		return false
	}
	l.load()
	if len(l.known) == 0 {
		// The first use of the key: the key lives only in the owner's chat.
		return l.add(login)
	}
	return hasLogin(l.known, login)
}

// forget drops the learned logins (/rekey).
func (l *miniLogins) forget() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loaded, l.known = true, nil
	if err := l.d.st.Delete(context.Background(), miniLoginsKey); err != nil {
		l.d.log.Warn("mini app: forget the logins", "err", err)
	}
}
