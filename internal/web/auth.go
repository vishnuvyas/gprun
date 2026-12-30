package web

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"gpurun/internal/rpcauth"
)

// ---- sessions ----

const (
	cookieName     = "gpurun_session"
	cookieNameTLS  = "__Host-gpurun_session" // the prefix makes browsers insist on Secure, Path=/ and no Domain
	sessionVersion = "v1"
	maxLoginBody   = 4 << 10
)

// authenticator checks tokens and signs session cookies. The signing key is random per server start,
// so restarting the server (or rotating tokens by restarting) ends every session.
type authenticator struct {
	az     *rpcauth.Authorizer
	key    []byte
	ttl    time.Duration
	noAuth bool
	tls    bool
	now    func() time.Time
}

func newAuthenticator(cfg Config) (*authenticator, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	return &authenticator{az: rpcauth.NewAuthorizer(cfg.Tokens), key: key, ttl: cfg.SessionTTL, noAuth: cfg.NoAuth, tls: cfg.TLS, now: cfg.Now}, nil
}

func (a *authenticator) name() string {
	if a.tls {
		return cookieNameTLS
	}
	return cookieName
}

func (a *authenticator) mac(payload []byte) []byte {
	m := hmac.New(sha256.New, a.key)
	m.Write([]byte("gpurun-web-session-" + sessionVersion + "\x00"))
	m.Write(payload)
	return m.Sum(nil)
}

// session payload: expiry (unix seconds, big endian) | role | 8 random bytes.
func (a *authenticator) issue(role rpcauth.Role) (value string, expires time.Time) {
	expires = a.now().Add(a.ttl)
	p := make([]byte, 17)
	binary.BigEndian.PutUint64(p, uint64(expires.Unix()))
	p[8] = byte(role)
	rand.Read(p[9:])
	enc := base64.RawURLEncoding
	return sessionVersion + "." + enc.EncodeToString(p) + "." + enc.EncodeToString(a.mac(p)), expires
}

// verify returns the role and expiry of a valid, unexpired session cookie value.
func (a *authenticator) verify(v string) (rpcauth.Role, time.Time, bool) {
	parts := strings.Split(v, ".")
	if len(parts) != 3 || parts[0] != sessionVersion {
		return 0, time.Time{}, false
	}
	enc := base64.RawURLEncoding
	p, err1 := enc.DecodeString(parts[1])
	m, err2 := enc.DecodeString(parts[2])
	if err1 != nil || err2 != nil || len(p) != 17 {
		return 0, time.Time{}, false
	}
	if !hmac.Equal(m, a.mac(p)) {
		return 0, time.Time{}, false
	}
	exp := time.Unix(int64(binary.BigEndian.Uint64(p)), 0)
	if !a.now().Before(exp) {
		return 0, time.Time{}, false
	}
	role := rpcauth.Role(p[8])
	if !role.CanView() {
		return 0, time.Time{}, false
	}
	return role, exp, true
}

func (a *authenticator) setCookie(w http.ResponseWriter, value string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name: a.name(), Value: value, Path: "/", Expires: expires, MaxAge: int(expires.Sub(a.now()).Seconds()),
		HttpOnly: true, Secure: a.tls, SameSite: http.SameSiteStrictMode,
	})
}

func (a *authenticator) clearCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: a.name(), Value: "", Path: "/", MaxAge: -1, Expires: time.Unix(0, 0),
		HttpOnly: true, Secure: a.tls, SameSite: http.SameSiteStrictMode})
}

// identity is who a request is.
type identity struct {
	role    rpcauth.Role
	expires time.Time // session expiry (zero for a bearer token or no-auth)
	via     string    // "none" | "bearer" | "cookie"
}

type authResult int

const (
	authOK   authResult = iota
	authNone            // no credentials
	authBad             // credentials present but invalid/expired
)

// identify looks at the Authorization header first (API clients), then the session cookie.
func (a *authenticator) identify(r *http.Request) (identity, authResult) {
	if a.noAuth {
		return identity{role: rpcauth.RoleView | rpcauth.RoleSubmit, via: "none"}, authOK
	}
	if h := r.Header.Get("Authorization"); h != "" {
		tok, ok := rpcauth.BearerToken(h)
		if !ok {
			return identity{}, authBad
		}
		role := a.az.Roles(tok)
		if role == 0 {
			return identity{}, authBad
		}
		return identity{role: role, via: "bearer"}, authOK
	}
	if c, err := r.Cookie(a.name()); err == nil && c.Value != "" {
		role, exp, ok := a.verify(c.Value)
		if !ok {
			return identity{}, authBad
		}
		return identity{role: role, expires: exp, via: "cookie"}, authOK
	}
	return identity{}, authNone
}

// require wraps a handler: 401 without valid credentials, 403 for a token that may not view (a
// worker token), 429 for an address locked out by repeated failed bearer attempts.
func (s *Server) require(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ip := clientIP(r)
		id, res := s.auth.identify(r)
		if res == authBad && r.Header.Get("Authorization") != "" {
			// A wrong bearer token is a guess like a wrong login.
			if wait := s.lim.fail(ip); wait > 0 {
				tooMany(w, wait)
				return
			}
		}
		switch res {
		case authNone:
			w.Header().Set("WWW-Authenticate", `Bearer realm="gpurun"`)
			writeErr(w, http.StatusUnauthorized, "unauthenticated", "log in at /login or send an Authorization: Bearer token")
			return
		case authBad:
			if r.Header.Get("Authorization") == "" {
				s.auth.clearCookie(w) // an expired or tampered session: drop it
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="gpurun"`)
			writeErr(w, http.StatusUnauthorized, "unauthenticated", "invalid or expired credentials")
			return
		}
		if !id.role.CanView() {
			writeErr(w, http.StatusForbidden, "forbidden", "this token may not view the dashboard (worker tokens cannot; use a view or submit token)")
			return
		}
		h(w, r)
	}
}

func tooMany(w http.ResponseWriter, wait time.Duration) {
	w.Header().Set("Retry-After", itoa(int(wait.Seconds())+1))
	writeErr(w, http.StatusTooManyRequests, "rate_limited", "too many failed attempts from this address; try again in "+wait.Round(time.Second).String())
}

func itoa(n int) string { return strconv.Itoa(n) }

// ---- login rate limiting ----

// loginLimiter locks an address out after `failures` failed attempts within `window`: for `lockout`,
// doubling with each further failure while locked, up to 15 minutes. A success clears the address.
// Addresses are the TCP peer (X-Forwarded-For is never trusted). At most maxTracked addresses are
// remembered (oldest dropped), so it cannot be used to exhaust memory.
type loginLimiter struct {
	mu       sync.Mutex
	now      func() time.Time
	failures int
	window   time.Duration
	lockout  time.Duration
	byIP     map[string]*ipState
}

type ipState struct {
	fails       int
	first       time.Time
	lockedUntil time.Time
	level       int // lockouts served so far
	last        time.Time
}

const (
	maxTracked = 10000
	maxLockout = 15 * time.Minute
)

func newLoginLimiter(cfg Config) *loginLimiter {
	l := &loginLimiter{now: cfg.Now, failures: cfg.LoginFailures, window: cfg.LoginWindow, lockout: cfg.LoginLockout, byIP: map[string]*ipState{}}
	if l.failures <= 0 {
		l.failures = 5
	}
	if l.window <= 0 {
		l.window = 5 * time.Minute
	}
	if l.lockout <= 0 {
		l.lockout = time.Minute
	}
	return l
}

// blocked returns how long the address is still locked out (0 = free to try).
func (l *loginLimiter) blocked(ip string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if st := l.byIP[ip]; st != nil {
		if d := st.lockedUntil.Sub(l.now()); d > 0 {
			return d
		}
	}
	return 0
}

// fail records a failed attempt and returns the lockout now in force (0 = none).
func (l *loginLimiter) fail(ip string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	st := l.byIP[ip]
	if st == nil {
		if len(l.byIP) >= maxTracked {
			l.evictLocked(now)
		}
		st = &ipState{first: now}
		l.byIP[ip] = st
	}
	st.last = now
	if d := st.lockedUntil.Sub(now); d > 0 {
		// Attempts while locked out extend it.
		st.level++
		st.lockedUntil = now.Add(l.duration(st.level))
		return st.lockedUntil.Sub(now)
	}
	if now.Sub(st.first) > l.window {
		st.fails, st.first = 0, now
	}
	st.fails++
	if st.fails >= l.failures {
		st.fails, st.first = 0, now
		st.lockedUntil = now.Add(l.duration(st.level))
		st.level++
		return st.lockedUntil.Sub(now)
	}
	return 0
}

func (l *loginLimiter) duration(level int) time.Duration {
	d := l.lockout
	for i := 0; i < level && d < maxLockout; i++ {
		d *= 2
	}
	return min(d, maxLockout)
}

func (l *loginLimiter) success(ip string) {
	l.mu.Lock()
	delete(l.byIP, ip)
	l.mu.Unlock()
}

// evictLocked drops the least recently seen address that is not locked out; if every one is, the
// least recently seen of all (the table never grows past maxTracked).
func (l *loginLimiter) evictLocked(now time.Time) {
	var oldest, oldestLocked string
	var ot, olt time.Time
	for ip, st := range l.byIP {
		if st.lockedUntil.After(now) {
			if oldestLocked == "" || st.last.Before(olt) {
				oldestLocked, olt = ip, st.last
			}
			continue
		}
		if oldest == "" || st.last.Before(ot) {
			oldest, ot = ip, st.last
		}
	}
	if oldest == "" {
		oldest = oldestLocked
	}
	if oldest != "" {
		delete(l.byIP, oldest)
	}
}

// ---- handlers ----

type sessionInfo struct {
	Authenticated bool    `json:"authenticated"`
	AuthRequired  bool    `json:"auth_required"`
	Role          *string `json:"role"`
	ExpiresAt     *string `json:"expires_at"`
}

func roleWord(r rpcauth.Role) string {
	switch {
	case r&rpcauth.RoleSubmit != 0:
		return "submit"
	case r&rpcauth.RoleView != 0:
		return "view"
	case r&rpcauth.RoleWorker != 0:
		return "worker"
	}
	return "none"
}

// handleSession tells the UI whether it needs to show the login page. Public.
func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	out := sessionInfo{AuthRequired: !s.cfg.NoAuth}
	if id, res := s.auth.identify(r); res == authOK && id.role.CanView() {
		out.Authenticated = true
		rw := roleWord(id.role)
		if s.cfg.NoAuth {
			rw = "none"
		}
		out.Role = &rw
		if !id.expires.IsZero() {
			out.ExpiresAt = apiTime(id.expires)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func apiTime(t time.Time) *string {
	s := t.UTC().Format(time.RFC3339)
	return &s
}

// sameOrigin refuses cross-site form posts (login CSRF): browsers send Origin on POST, and
// Sec-Fetch-Site on all fetches. Non-browser clients send neither and pass.
func sameOrigin(r *http.Request) bool {
	if sfs := r.Header.Get("Sec-Fetch-Site"); sfs != "" && sfs != "same-origin" && sfs != "none" {
		return false
	}
	if o := r.Header.Get("Origin"); o != "" && o != "null" {
		u, err := url.Parse(o)
		if err != nil || u.Host != r.Host {
			return false
		}
	} else if o == "null" {
		return false
	}
	return true
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		s.ui.ServeHTTP(w, r) // the page itself: the UI's #/login view
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST a token to /login (form field `token` or JSON {\"token\": ...})")
		return
	}
	asForm := !isJSON(r)
	if !sameOrigin(r) {
		writeErr(w, http.StatusForbidden, "forbidden", "cross-site login request refused")
		return
	}
	if s.cfg.NoAuth {
		// Nothing to log into; answer like a success so the UI proceeds.
		if asForm {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "role": nil, "auth_required": false})
		return
	}
	ip := clientIP(r)
	if wait := s.lim.blocked(ip); wait > 0 {
		tooMany(w, wait)
		return
	}
	tok, err := readLoginToken(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	role := s.auth.az.Roles(tok)
	if role == 0 {
		if wait := s.lim.fail(ip); wait > 0 {
			s.log.Warn("web login locked out", "ip", ip, "for", wait.String())
			tooMany(w, wait)
			return
		}
		if asForm {
			http.Redirect(w, r, "/#/login?error=invalid", http.StatusSeeOther)
			return
		}
		writeErr(w, http.StatusUnauthorized, "unauthenticated", "invalid token")
		return
	}
	if !role.CanView() {
		// A valid worker token: tell the operator why it is refused, without a session.
		writeErr(w, http.StatusForbidden, "forbidden", "this token may not view the dashboard (worker tokens cannot; use a view or submit token)")
		return
	}
	s.lim.success(ip)
	val, exp := s.auth.issue(role)
	s.auth.setCookie(w, val, exp)
	s.log.Info("web login", "ip", ip, "role", role.String())
	if asForm {
		http.Redirect(w, r, safeNext(r.FormValue("next")), http.StatusSeeOther)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "role": roleWord(role), "expires_at": exp.UTC().Format(time.RFC3339)})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && !sameOrigin(r) {
		writeErr(w, http.StatusForbidden, "forbidden", "cross-site request refused")
		return
	}
	s.auth.clearCookie(w)
	if r.Method == http.MethodGet {
		http.Redirect(w, r, "/#/login", http.StatusSeeOther)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func isJSON(r *http.Request) bool {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && mt == "application/json"
}

func readLoginToken(r *http.Request) (string, error) {
	body := http.MaxBytesReader(nil, r.Body, maxLoginBody)
	if isJSON(r) {
		var in struct {
			Token string `json:"token"`
		}
		if err := json.NewDecoder(io.LimitReader(body, maxLoginBody)).Decode(&in); err != nil {
			return "", errors.New("body must be JSON {\"token\": \"...\"}")
		}
		return strings.TrimSpace(in.Token), nil
	}
	r.Body = body
	if err := r.ParseForm(); err != nil {
		return "", errors.New("body must be a form with a `token` field")
	}
	return strings.TrimSpace(r.PostForm.Get("token")), nil
}

// safeNext keeps post-login redirects on this site: a path starting with a single slash.
func safeNext(next string) string {
	if next == "" || !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.ContainsAny(next, "\\\r\n") {
		return "/"
	}
	return next
}

// decodePayloadForTest and encodeForTest let tests forge cookies without exporting the format.
func (a *authenticator) decodePayloadForTest(b64 string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(b64)
}

func encodeForTest(p []byte) string { return base64.RawURLEncoding.EncodeToString(p) }
