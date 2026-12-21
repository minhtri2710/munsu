package web

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/minhtri2710/munsu/internal/device"
)

const (
	sessionCookie = "munsu_session"
	sessionTTL    = 12 * time.Hour
	deviceCookie  = "munsu_device"
	// deviceTTL is the device cookie's Max-Age, the most browsers keep.
	deviceTTL = 400 * 24 * time.Hour
)

// sessions holds the browser sessions sign-in opened. A session id is random and lives only in
// this process's memory and the browser's cookie. Each keeps, in memory only, the token that
// opened it, so a session ends with that token: one a reload rotated out admits nothing.
type sessions struct {
	mu   sync.Mutex
	ids  map[string]session
	now  func() time.Time
	auth AuthPolicy
}

type session struct {
	exp   time.Time
	token string
}

func newSessions(auth AuthPolicy) *sessions {
	return &sessions{ids: map[string]session{}, now: time.Now, auth: auth}
}

func (s *sessions) open(token string) (string, time.Time) {
	id := rand.Text()
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for k, v := range s.ids {
		if !now.Before(v.exp) {
			delete(s.ids, k)
		}
	}
	exp := now.Add(sessionTTL)
	s.ids[id] = session{exp, token}
	return id, exp
}

func (s *sessions) valid(id string) bool {
	s.mu.Lock()
	v, ok := s.ids[id]
	s.mu.Unlock()
	return ok && s.now().Before(v.exp) && s.auth(v.token)
}

func (s *sessions) close(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.ids, id)
}

func cookie(r *http.Request, name string) string {
	c, err := r.Cookie(name)
	if err != nil {
		return ""
	}
	return c.Value
}

func cookieID(r *http.Request) string { return cookie(r, sessionCookie) }

// who is the principal authed admitted: a bearer, a sign-in session or a paired device.
type who struct{ session, device string }

type whoKey struct{}

func whoOf(r *http.Request) who {
	w, _ := r.Context().Value(whoKey{}).(who)
	return w
}

// key names the principal for a terminal view, which only its own principal posts to; a
// bearer's is "".
func (w who) key() string {
	if w.device != "" {
		return "device " + w.device
	}
	return w.session
}

// live reports whether a principal is still admitted: a session not ended, a device not revoked.
func (s *server) live(w who) bool {
	switch {
	case w.device != "":
		return s.cfg.LAN != nil && s.cfg.LAN.Devices.Known(w.device)
	case w.session != "":
		return s.sessions.valid(w.session)
	}
	return true
}

// local reports whether r may use the API token: always with LAN pairing off, where the host's
// listener is loopback, else only from a loopback address.
func (s *server) local(r *http.Request) bool {
	return s.cfg.LAN == nil || device.Loopback(r.RemoteAddr)
}

// authed admits a request with a valid bearer header or session cookie from a local address,
// or, with LAN pairing on, a paired device's cookie from anywhere. A bearer header that does not
// check, or comes from the LAN, is refused outright. Otherwise a page navigation goes to
// sign-in, and anything else (htmx, fetch, a POST) gets 401.
func (s *server) authed(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		admit := func(p who) { next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), whoKey{}, p))) }
		local := s.local(r)
		if values := r.Header.Values("Authorization"); len(values) > 0 {
			scheme, token, _ := strings.Cut(values[0], " ")
			if local && len(values) == 1 && strings.EqualFold(scheme, "Bearer") && token != "" && s.cfg.Auth(token) {
				admit(who{})
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="munsu"`)
			http.Error(w, "valid bearer token required", http.StatusUnauthorized)
			return
		}
		if id := cookieID(r); local && id != "" && s.sessions.valid(id) {
			admit(who{session: id})
			return
		}
		if token := cookie(r, deviceCookie); s.cfg.LAN != nil && token != "" {
			d, err := s.cfg.LAN.Devices.Check(token)
			if err == nil {
				admit(who{device: d.ID})
				return
			}
			if !errors.Is(err, device.ErrToken) {
				s.cfg.Log.Printf("web: %s %s: devices.yaml: %v", r.Method, r.URL.Path, err)
			}
		}
		mode := r.Header.Get("Sec-Fetch-Mode")
		// An event stream is never a page, so it gets 401, not the sign-in page.
		navigation := (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.Header.Get("HX-Request") == "" &&
			r.Header.Get("X-Requested-With") == "" && !strings.Contains(r.Header.Get("Accept"), "text/event-stream") &&
			(mode == "" || mode == "navigate")
		if navigation {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		w.Header().Set("HX-Redirect", "/login")
		http.Error(w, "sign in required", http.StatusUnauthorized)
	})
}

// login opens a session for a token the policy accepts, from a local address only: on the LAN
// the page says to scan a pairing code instead. Cross-origin posts never reach it: New wraps
// every route in the same-origin check.
func (s *server) login(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "the sign-in form did not parse", http.StatusBadRequest)
		return
	}
	if !s.local(r) {
		s.render(w, r, http.StatusUnauthorized, loginPage(false, true))
		return
	}
	token := strings.TrimSpace(r.PostForm.Get("token"))
	if token == "" || !s.cfg.Auth(token) {
		s.render(w, r, http.StatusUnauthorized, loginPage(true, false))
		return
	}
	s.signIn(w, r, token)
}

// open is the one-click sign-in link serve prints: from a local address only, a one-time code
// that is live opens a session bound to the API token in force now, and the code is used up. A
// wrong, expired or used code, or a request from the LAN, opens nothing, and the LAN's request
// leaves the code alone. The code is in the URL, so the response says not to cache it or send
// it on as a referrer (secure sets both).
func (s *server) open(w http.ResponseWriter, r *http.Request) {
	if !s.local(r) {
		s.render(w, r, http.StatusUnauthorized, loginPage(false, true))
		return
	}
	if err := s.cfg.Open.Codes.Redeem(r.URL.Query().Get("code"), device.Source(r.RemoteAddr)); err != nil {
		s.render(w, r, http.StatusUnauthorized, loginPage(false, false))
		return
	}
	s.signIn(w, r, s.cfg.Open.Token())
}

// signIn ends the session r holds, opens one bound to token and goes to the task list.
func (s *server) signIn(w http.ResponseWriter, r *http.Request, token string) {
	if old := cookieID(r); old != "" {
		s.sessions.close(old)
	}
	id, exp := s.sessions.open(token)
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: id, Path: "/", Expires: exp, HttpOnly: true,
		Secure: r.TLS != nil, SameSite: http.SameSiteStrictMode})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// logout ends the session; a device's sign-out unpairs it, since its token goes with the cookie.
func (s *server) logout(w http.ResponseWriter, r *http.Request) {
	if p := whoOf(r); p.device != "" {
		if err := s.cfg.LAN.Devices.Revoke(p.device); err != nil && !errors.Is(err, device.ErrNoDevice) {
			s.cfg.Log.Printf("web: sign-out of device %s: %v", p.device, err)
		}
		http.SetCookie(w, &http.Cookie{Name: deviceCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true,
			Secure: true, SameSite: http.SameSiteStrictMode})
	}
	if id := cookieID(r); id != "" {
		s.sessions.close(id)
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true,
		Secure: r.TLS != nil, SameSite: http.SameSiteStrictMode})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}
