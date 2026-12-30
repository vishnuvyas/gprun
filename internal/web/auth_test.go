package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"gpurun/internal/rpcauth"
)

func TestHealthzAndHeadersOnEveryResponse(t *testing.T) {
	e := newEnv(t)
	c := e.http("")
	paths := []string{"/healthz", "/", "/index.html", "/some/spa/route", "/api/v1/summary", "/api/v1/nope", "/missing.js", "/blobs/sha256:" + strings.Repeat("0", 64)}
	for _, p := range paths {
		resp, _ := c.get(p) // most of these are 401/404: the headers must be there anyway
		h := resp.Header
		want := map[string]string{
			"Content-Security-Policy":      csp,
			"Cross-Origin-Opener-Policy":   "same-origin",
			"Cross-Origin-Embedder-Policy": "require-corp",
			"X-Content-Type-Options":       "nosniff",
			"Referrer-Policy":              "no-referrer",
		}
		for k, v := range want {
			if h.Get(k) != v {
				t.Errorf("%s %s: %s = %q, want %q", p, resp.Status, k, h.Get(k), v)
			}
		}
	}
	resp, body := c.get("/healthz")
	if resp.StatusCode != 200 || string(body) != "ok\n" {
		t.Errorf("healthz: %d %q (no auth needed)", resp.StatusCode, body)
	}
	// The CSP is exactly the contract's.
	const wantCSP = "default-src 'self'; script-src 'self' 'wasm-unsafe-eval'; style-src 'self'; connect-src 'self'; worker-src 'self' blob:; img-src 'self' data:"
	if csp != wantCSP {
		t.Errorf("CSP drifted from WEB.md section 2:\n%s", csp)
	}
}

func TestAuthMatrix(t *testing.T) {
	e := newEnv(t, envOpts{web: func(c *Config) { c.LoginFailures = 1000 }})
	api := []string{"/api/v1/summary", "/api/v1/workers", "/api/v1/jobs", "/api/v1/stream"}
	check := func(name, tok string, want int) {
		t.Helper()
		for _, p := range api {
			if p == "/api/v1/stream" && want == 200 {
				continue // a long-lived stream: covered in stream tests
			}
			c := e.http(tok)
			resp, body := c.get(p)
			if resp.StatusCode != want {
				t.Errorf("%s GET %s: %d, want %d (%s)", name, p, resp.StatusCode, want, body)
			}
			if want != 200 {
				var eb errBody
				if json.Unmarshal(body, &eb) != nil || eb.Error.Code == "" {
					t.Errorf("%s GET %s: error body %q is not the contract's {error:{code,message}}", name, p, body)
				}
			}
		}
	}
	check("no credentials", "", 401)
	check("wrong token", "nope-"+tokView, 401)
	check("worker token", tokWorker, 403)
	check("view token", tokView, 200)
	check("submit token", tokSubmit, 200)
	// Prefix/suffix variants of a valid token are not valid.
	check("token prefix", tokView[:len(tokView)-1], 401)
	check("token plus byte", tokView+"x", 401)
}

func TestLoginCookieFlow(t *testing.T) {
	e := newEnv(t)
	c := e.http("")
	if resp, _ := c.get("/api/v1/summary"); resp.StatusCode != 401 {
		t.Fatalf("before login: %d", resp.StatusCode)
	}
	resp := c.login(tokView)
	if resp.StatusCode != 200 {
		t.Fatalf("login: %d", resp.StatusCode)
	}
	ck := resp.Header.Get("Set-Cookie")
	for _, want := range []string{cookieName + "=", "HttpOnly", "SameSite=Strict", "Path=/", "Max-Age="} {
		if !strings.Contains(ck, want) {
			t.Errorf("Set-Cookie %q lacks %q", ck, want)
		}
	}
	if strings.Contains(ck, "Secure") {
		t.Errorf("plain HTTP session cookie must not be Secure: %q", ck)
	}
	if strings.Contains(ck, tokView) {
		t.Error("the token must never appear in the cookie")
	}
	if resp, _ := c.get("/api/v1/summary"); resp.StatusCode != 200 {
		t.Fatalf("with cookie: %d", resp.StatusCode)
	}
	var s sessionInfo
	c.getJSON("/api/v1/session", &s)
	if !s.Authenticated || s.Role == nil || *s.Role != "view" || !s.AuthRequired || s.ExpiresAt == nil {
		t.Errorf("session: %+v", s)
	}
	// logout clears it
	resp, _ = c.do("POST", "/logout", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Set-Cookie"), "Max-Age=0") && !strings.Contains(resp.Header.Get("Set-Cookie"), "Max-Age=-1") {
		t.Errorf("logout: %d %q", resp.StatusCode, resp.Header.Get("Set-Cookie"))
	}
	if resp, _ := c.get("/api/v1/summary"); resp.StatusCode != 401 {
		t.Errorf("after logout: %d", resp.StatusCode)
	}
	// worker tokens get no session
	resp = e.http("").login(tokWorker)
	if resp.StatusCode != 403 || resp.Header.Get("Set-Cookie") != "" {
		t.Errorf("worker login: %d %q", resp.StatusCode, resp.Header.Get("Set-Cookie"))
	}
	// the submit token may log in
	if resp := e.http("").login(tokSubmit); resp.StatusCode != 200 {
		t.Errorf("submit login: %d", resp.StatusCode)
	}
}

func TestLoginForm(t *testing.T) {
	e := newEnv(t)
	c := e.http("")
	form := url.Values{"token": {tokView}, "next": {"/#/workers"}}
	resp, _ := c.do("POST", "/login", strings.NewReader(form.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if resp.StatusCode != 303 || resp.Header.Get("Location") != "/#/workers" || !strings.Contains(resp.Header.Get("Set-Cookie"), cookieName) {
		t.Errorf("form login: %d %q %q", resp.StatusCode, resp.Header.Get("Location"), resp.Header.Get("Set-Cookie"))
	}
	// open-redirect attempts fall back to /
	for _, next := range []string{"//evil.example", "https://evil.example", `/\evil`} {
		form := url.Values{"token": {tokView}, "next": {next}}
		resp, _ := e.http("").do("POST", "/login", strings.NewReader(form.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
		if resp.Header.Get("Location") != "/" {
			t.Errorf("next=%q redirected to %q", next, resp.Header.Get("Location"))
		}
	}
	// a bad token via the form goes back to the login view
	form = url.Values{"token": {"bad"}}
	resp, _ = e.http("").do("POST", "/login", strings.NewReader(form.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if resp.StatusCode != 303 || !strings.HasPrefix(resp.Header.Get("Location"), "/#/login") || resp.Header.Get("Set-Cookie") != "" {
		t.Errorf("bad form login: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	// GET /login is the UI (the #/login view), not an API error
	resp, body := c.get("/login")
	if resp.StatusCode != 200 || !strings.Contains(string(body), "<html") {
		t.Errorf("GET /login: %d", resp.StatusCode)
	}
}

func TestCookieTamperAndExpiry(t *testing.T) {
	e := newEnv(t)
	c := e.http("")
	resp := c.login(tokView)
	var cookie *http.Cookie
	for _, ck := range resp.Cookies() {
		if ck.Name == cookieName {
			cookie = ck
		}
	}
	if cookie == nil {
		t.Fatal("no cookie")
	}
	raw := func(v string) int {
		req, _ := http.NewRequest("GET", e.ts.URL+"/api/v1/summary", nil)
		req.AddCookie(&http.Cookie{Name: cookieName, Value: v})
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		return r.StatusCode
	}
	if raw(cookie.Value) != 200 {
		t.Fatal("the issued cookie must work")
	}
	parts := strings.Split(cookie.Value, ".")
	// flip a bit of the MAC, of the payload, escalate the role byte, truncate, swap version
	mut := func(s string) string { // change the last char to another valid base64url char
		last := s[len(s)-1]
		repl := byte('A')
		if last == 'A' {
			repl = 'B'
		}
		return s[:len(s)-1] + string(repl)
	}
	for name, v := range map[string]string{
		"mac bit flip":   parts[0] + "." + parts[1] + "." + mut(parts[2]),
		"payload edit":   parts[0] + "." + mut(parts[1]) + "." + parts[2],
		"truncated":      parts[0] + "." + parts[1],
		"other version":  "v2." + parts[1] + "." + parts[2],
		"empty mac":      parts[0] + "." + parts[1] + ".",
		"garbage":        "not-a-cookie",
		"role escalated": forgeRole(t, e, parts),
	} {
		if got := raw(v); got != 401 {
			t.Errorf("%s: %d, want 401", name, got)
		}
	}
	// A cookie signed with another key (another server instance) is rejected.
	other := newEnv(t)
	oc := other.http("")
	var ock *http.Cookie
	for _, ck := range oc.login(tokView).Cookies() {
		ock = ck
	}
	if raw(ock.Value) != 401 {
		t.Error("a cookie of another server instance was accepted")
	}
	// Expiry: advance the server clock past the 12 h TTL.
	e.advance(12*time.Hour + time.Minute)
	if got := raw(cookie.Value); got != 401 {
		t.Errorf("expired cookie: %d", got)
	}
	// an expired cookie is cleared by the 401
	req, _ := http.NewRequest("GET", e.ts.URL+"/api/v1/summary", nil)
	req.AddCookie(cookie)
	r, _ := http.DefaultClient.Do(req)
	r.Body.Close()
	if !strings.Contains(r.Header.Get("Set-Cookie"), "Max-Age=0") && !strings.Contains(r.Header.Get("Set-Cookie"), "Max-Age=-1") {
		t.Errorf("expired session cookie not cleared: %q", r.Header.Get("Set-Cookie"))
	}
	// and a fresh login works again
	if e.http("").login(tokView).StatusCode != 200 {
		t.Error("login after expiry")
	}
}

// forgeRole re-encodes the payload with the worker-only role byte but keeps the old MAC.
func forgeRole(t *testing.T, e *env, parts []string) string {
	t.Helper()
	p, err := e.web.auth.decodePayloadForTest(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	p[8] = byte(rpcauth.RoleSubmit | rpcauth.RoleWorker)
	return parts[0] + "." + encodeForTest(p) + "." + parts[2]
}

func TestBruteForceLimiting(t *testing.T) {
	e := newEnv(t, envOpts{web: func(c *Config) { c.LoginFailures, c.LoginLockout = 3, time.Minute }})
	c := e.http("")
	for i := 0; i < 2; i++ {
		if resp := c.login("wrong"); resp.StatusCode != 401 {
			t.Fatalf("attempt %d: %d", i, resp.StatusCode)
		}
	}
	resp := c.login("wrong")
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("third failure: %d retry-after %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	// Locked out: even the right token is refused, and so is the API with a wrong bearer.
	if resp := c.login(tokView); resp.StatusCode != 429 {
		t.Errorf("correct token while locked: %d", resp.StatusCode)
	}
	// After the lockout it works and the counter is cleared.
	e.advance(2 * time.Minute)
	if resp := c.login(tokView); resp.StatusCode != 200 {
		t.Errorf("after lockout: %d", resp.StatusCode)
	}
	for i := 0; i < 2; i++ {
		c.login("wrong")
	}
	if resp := c.login(tokView); resp.StatusCode != 200 {
		t.Errorf("a success resets the failure count: %d", resp.StatusCode)
	}

	// Wrong bearer tokens count as guesses too.
	e2 := newEnv(t, envOpts{web: func(c *Config) { c.LoginFailures = 3 }})
	bc := e2.http("guess")
	var codes []int
	for i := 0; i < 5; i++ {
		resp, _ := bc.get("/api/v1/summary")
		codes = append(codes, resp.StatusCode)
	}
	if codes[0] != 401 || codes[4] != 429 {
		t.Errorf("bearer guesses: %v", codes)
	}
	// lockouts grow with repeated failures while locked
	l := newLoginLimiter(Config{Now: time.Now, LoginFailures: 1, LoginLockout: time.Second})
	d1 := l.fail("1.2.3.4")
	d2 := l.fail("1.2.3.4")
	d3 := l.fail("1.2.3.4")
	if !(d1 > 0 && d2 > d1 && d3 > d2) || d3 > maxLockout {
		t.Errorf("lockouts %v %v %v", d1, d2, d3)
	}
	// memory is bounded
	for i := 0; i < maxTracked+50; i++ {
		l2 := l
		l2.fail("ip-" + string(rune('a'+i%26)) + itoa(i))
	}
	if len(l.byIP) > maxTracked {
		t.Errorf("limiter tracks %d addresses", len(l.byIP))
	}
}

func TestLoginCSRFAndBadBodies(t *testing.T) {
	e := newEnv(t)
	good, _ := json.Marshal(map[string]string{"token": tokView})
	for name, hdr := range map[string]map[string]string{
		"cross-site origin":   {"Origin": "https://evil.example"},
		"null origin":         {"Origin": "null"},
		"sec-fetch cross":     {"Sec-Fetch-Site": "cross-site"},
		"sec-fetch same-site": {"Sec-Fetch-Site": "same-site"},
	} {
		hdr["Content-Type"] = "application/json"
		resp, _ := e.http("").do("POST", "/login", bytes.NewReader(good), hdr)
		if resp.StatusCode != 403 || resp.Header.Get("Set-Cookie") != "" {
			t.Errorf("%s: %d", name, resp.StatusCode)
		}
	}
	hdr := map[string]string{"Content-Type": "application/json", "Origin": e.ts.URL, "Sec-Fetch-Site": "same-origin"}
	if resp, _ := e.http("").do("POST", "/login", bytes.NewReader(good), hdr); resp.StatusCode != 200 {
		t.Errorf("same-origin login: %d", resp.StatusCode)
	}
	for name, body := range map[string]string{"not json": "{", "empty": "{}", "huge": `{"token":"` + strings.Repeat("a", 1<<20) + `"}`} {
		resp, _ := e.http("").do("POST", "/login", strings.NewReader(body), map[string]string{"Content-Type": "application/json"})
		if resp.StatusCode != 400 && resp.StatusCode != 401 {
			t.Errorf("%s: %d", name, resp.StatusCode)
		}
	}
	if resp, _ := e.http("").do("GET", "/api/v1/summary", nil, nil); resp.StatusCode != 401 {
		t.Error("summary without auth")
	}
	for _, m := range []string{"POST", "PUT", "DELETE", "PATCH"} {
		resp, body := e.http(tokView).do(m, "/api/v1/jobs", strings.NewReader("{}"), nil)
		if resp.StatusCode != 405 || resp.Header.Get("Allow") == "" {
			t.Errorf("%s /api/v1/jobs: %d %s (the API is read-only)", m, resp.StatusCode, body)
		}
	}
}

func TestInsecureNoAuthLoopback(t *testing.T) {
	e := newEnv(t, envOpts{noAU: true})
	c := e.http("")
	if resp, _ := c.get("/api/v1/summary"); resp.StatusCode != 200 {
		t.Fatalf("no-auth summary: %d", resp.StatusCode)
	}
	var s sessionInfo
	c.getJSON("/api/v1/session", &s)
	if !s.Authenticated || s.AuthRequired {
		t.Errorf("session: %+v", s)
	}
	if resp := c.login("anything"); resp.StatusCode != 200 {
		t.Errorf("login in no-auth mode: %d", resp.StatusCode)
	}
	// DNS rebinding: a request addressed to another host name is refused.
	resp, _ := c.do("GET", "/api/v1/summary", nil, map[string]string{"Host": "evil.example"})
	if resp.StatusCode != 403 {
		t.Errorf("foreign Host header: %d", resp.StatusCode)
	}
	for _, h := range []string{"localhost:8080", "127.0.0.1:1", "[::1]:9"} {
		if resp, _ := c.do("GET", "/healthz", nil, map[string]string{"Host": h}); resp.StatusCode != 200 {
			t.Errorf("Host %s: %d", h, resp.StatusCode)
		}
	}
	if resp, _ := c.do("GET", "/api/v1/summary", nil, map[string]string{"Sec-Fetch-Site": "cross-site"}); resp.StatusCode != 403 {
		t.Errorf("cross-site fetch: %d", resp.StatusCode)
	}
	if resp, _ := c.do("GET", "/api/v1/summary", nil, map[string]string{"Sec-Fetch-Site": "same-origin"}); resp.StatusCode != 200 {
		t.Errorf("same-origin fetch: %d", resp.StatusCode)
	}
}

func TestNewRefusesUnsafeConfigs(t *testing.T) {
	e := newEnv(t)
	if _, err := New(Config{Server: e.srv, NoAuth: true, Addr: "0.0.0.0:8080"}); err == nil {
		t.Error("NoAuth on a non-loopback address accepted")
	}
	if _, err := New(Config{Server: e.srv, Tokens: rpcauth.Tokens{"x": rpcauth.RoleWorker}}); err == nil {
		t.Error("only a worker token: nobody could log in, must be refused")
	}
	if _, err := New(Config{Server: e.srv, NoAuth: true, Tokens: rpcauth.Tokens{"x": rpcauth.RoleView}}); err == nil {
		t.Error("NoAuth with tokens accepted")
	}
	if _, err := New(Config{}); err == nil {
		t.Error("no server accepted")
	}
}

func TestSecureCookieOnTLS(t *testing.T) {
	e := newEnv(t, envOpts{web: func(c *Config) { c.TLS = true }})
	resp := e.http("").login(tokView)
	ck := resp.Header.Get("Set-Cookie")
	if !strings.HasPrefix(ck, cookieNameTLS+"=") || !strings.Contains(ck, "Secure") || !strings.Contains(ck, "SameSite=Strict") {
		t.Errorf("TLS cookie: %q", ck)
	}
}

func TestSessionCookieNeverAcceptedForOtherName(t *testing.T) {
	// A cookie with the plain name must not authenticate a TLS-mode server (the __Host- prefix is the contract).
	e := newEnv(t, envOpts{web: func(c *Config) { c.TLS = true }})
	req, _ := http.NewRequest("GET", e.ts.URL+"/api/v1/summary", nil)
	val, _ := e.web.auth.issue(rpcauth.RoleSubmit)
	req.AddCookie(&http.Cookie{Name: cookieName, Value: val})
	r, _ := http.DefaultClient.Do(req)
	r.Body.Close()
	if r.StatusCode != 401 {
		t.Errorf("unprefixed cookie accepted by a TLS server: %d", r.StatusCode)
	}
}
