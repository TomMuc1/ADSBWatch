package web

// The optional password of the settings page (SPEC 4): while it is set, changing anything
// needs the cookie that unlocking hands out.

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"adsbwatch/internal/i18n"
)

const (
	unlockCookie = "adsbw_unlock"
	unlockFor    = 30 * 24 * time.Hour
	maxFails     = 5
	failPause    = 30 * time.Second
	forgetFails  = time.Hour // so that the list of devices stays short
	minPassword  = 6         // characters
	maxPassword  = 200       // bytes
)

// authFail counts the wrong passwords of one device in a row, and holds the pause they caused.
type authFail struct {
	n           int
	last, pause time.Time
}

// token is the cookie value: the expiry (Unix seconds) and its signature.
func token(secret []byte, expires time.Time) string {
	e := strconv.FormatInt(expires.Unix(), 10)
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(e))
	return e + "." + hex.EncodeToString(m.Sum(nil))
}

// locked reports whether a settings password is set and r carries no valid unlock cookie.
func (s *Server) locked(r *http.Request) bool {
	if s.Config == nil || !s.Config.SettingsPasswordSet() {
		return false
	}
	secret := s.Config.SettingsSecret()
	c, err := r.Cookie(unlockCookie)
	if secret == nil || err != nil {
		return true
	}
	i := strings.IndexByte(c.Value, '.')
	if i < 0 {
		return true
	}
	sec, err := strconv.ParseInt(c.Value[:i], 10, 64)
	if err != nil || !s.now().Before(time.Unix(sec, 0)) {
		return true
	}
	return !hmac.Equal([]byte(c.Value), []byte(token(secret, time.Unix(sec, 0))))
}

// guard answers 401 to everything but reading while the settings are locked.
func (s *Server) guard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead && s.locked(r) {
			s.refuse(w, r, http.StatusUnauthorized, i18n.E("err.auth.locked"))
			return
		}
		next(w, r)
	}
}

// refuse answers with the error in both shapes the settings page reads.
func (s *Server) refuse(w http.ResponseWriter, r *http.Request, code int, err error) {
	m := s.msg(r, err)
	writeJSONStatus(w, code, map[string]interface{}{"ok": false, "error": m, "errors": []string{m}})
}

// lockedConfig is the configuration without what only the settings page needs: the mail
// settings and the addresses of the receiver and of the aircraft list.
func lockedConfig(c configResponse) map[string]interface{} {
	var m map[string]interface{}
	b, err := json.Marshal(c)
	if err != nil || json.Unmarshal(b, &m) != nil {
		return map[string]interface{}{}
	}
	delete(m, "mail")
	delete(m, "mail_password_set")
	delete(m, "push")
	for _, k := range []string{"receiver", "reflist"} {
		if sub, ok := m[k].(map[string]interface{}); ok {
			delete(sub, "url")
			delete(sub, "urls")
		}
	}
	return m
}

func (s *Server) setUnlockCookie(w http.ResponseWriter) {
	secret := s.Config.SettingsSecret()
	if secret == nil {
		clearUnlockCookie(w)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: unlockCookie, Value: token(secret, s.now().Add(unlockFor)), Path: "/",
		MaxAge: int(unlockFor / time.Second), HttpOnly: true, SameSite: http.SameSiteStrictMode})
}

func clearUnlockCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: unlockCookie, Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
}

// authState serves GET /api/auth: is there a password, and may this browser change things.
func (s *Server) authState(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	if s.Config == nil {
		s.httpError(w, r, http.StatusNotFound, "err.web.no_settings")
		return
	}
	writeJSON(w, map[string]bool{"required": s.Config.SettingsPasswordSet(), "unlocked": !s.locked(r)})
}

// authUnlock serves POST /api/auth/unlock {"password"}.
func (s *Server) authUnlock(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password string `json:"password"`
	}
	if !s.postJSON(w, r, &req) {
		return
	}
	if !s.Config.SettingsPasswordSet() {
		writeJSON(w, map[string]bool{"ok": true})
		return
	}
	// One attempt at a time: parallel guesses cannot get around the pause.
	s.authMu.Lock()
	defer s.authMu.Unlock()
	// Another device cannot lock this one out. An IPv6 device can take any address of its network.
	ip := remoteIP(r)
	device := ip.String()
	if n := network64(ip); n != nil {
		device = n.String()
	}
	now, f := s.now(), s.authFails[device]
	if now.Before(f.pause) {
		s.refuse(w, r, http.StatusTooManyRequests, i18n.E("err.auth.wait"))
		return
	}
	if len(req.Password) > maxPassword || !s.Config.CheckSettingsPassword(req.Password) {
		if s.authFails == nil {
			s.authFails = map[string]authFail{}
		}
		for d, old := range s.authFails {
			if now.Sub(old.last) > forgetFails {
				delete(s.authFails, d)
			}
		}
		f.last = now
		if f.n++; f.n >= maxFails {
			f.n, f.pause = 0, now.Add(failPause)
		}
		s.authFails[device] = f
		s.refuse(w, r, http.StatusForbidden, i18n.E("err.auth.wrong"))
		return
	}
	delete(s.authFails, device)
	s.setUnlockCookie(w)
	writeJSON(w, map[string]bool{"ok": true})
}

// authLock serves POST /api/auth/lock {}: this browser is locked again.
func (s *Server) authLock(w http.ResponseWriter, r *http.Request) {
	var req struct{}
	if !s.postJSON(w, r, &req) {
		return
	}
	clearUnlockCookie(w)
	writeJSON(w, map[string]bool{"ok": true})
}

// authPassword serves POST /api/auth/password {"password"}: sets, changes or (with "")
// removes the password. All other devices are locked; this one stays unlocked.
func (s *Server) authPassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password *string `json:"password"`
	}
	if !s.postJSON(w, r, &req) {
		return
	}
	if s.locked(r) {
		s.refuse(w, r, http.StatusUnauthorized, i18n.E("err.auth.locked"))
		return
	}
	if req.Password == nil { // not the same as "": nothing must remove the password by accident
		s.httpError(w, r, http.StatusBadRequest, "err.web.bad_input")
		return
	}
	p := *req.Password
	if p != "" && (utf8.RuneCountInString(p) < minPassword || len(p) > maxPassword) {
		s.refuse(w, r, http.StatusUnprocessableEntity, i18n.E("err.auth.length", "min", minPassword, "max", maxPassword))
		return
	}
	if err := s.Config.SetSettingsPassword(p); err != nil {
		s.httpError(w, r, http.StatusInternalServerError, "err.web.password_save_failed", "error", err)
		return
	}
	s.setUnlockCookie(w)
	writeJSON(w, map[string]bool{"ok": true})
}
