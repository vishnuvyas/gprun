package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeUI(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestUIFallbackPageWithoutIndex(t *testing.T) {
	// The embedded ui/ has only README.md until the UI stream adds index.html: the built-in page is shown.
	if _, err := uiEmbed.ReadFile("ui/index.html"); err == nil {
		t.Skip("the embedded UI has an index.html now; the fallback is not in use")
	}
	e := newEnv(t)
	resp, body := e.http("").get("/")
	if resp.StatusCode != 200 || !strings.Contains(string(body), "/api/v1/summary") || !strings.Contains(string(body), "<h1>") {
		t.Errorf("fallback: %d %s", resp.StatusCode, body)
	}
	if strings.Contains(string(body), "<script") || strings.Contains(string(body), "style=") || strings.Contains(string(body), "<style") {
		t.Error("the fallback page must not need inline script or style (CSP)")
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/html; charset=utf-8" || resp.Header.Get("Cache-Control") != "no-cache" {
		t.Errorf("headers: %v", resp.Header)
	}
	// README.md is embedded but never served
	if resp, _ := e.http("").get("/README.md"); resp.StatusCode != 404 {
		t.Errorf("README served: %d", resp.StatusCode)
	}
}

func TestUIServing(t *testing.T) {
	dir := writeUI(t, map[string]string{
		"index.html":          "<!doctype html><title>x</title><script type=module src=/app.js></script>",
		"app.js":              "export const x = 1",
		"app.3f2a9c1b.js":     "export const hashed = 1",
		"style.css":           "body{}",
		"preview/runtime.mjs": "export {}",
		"preview/guest.wasm":  "\x00asm",
		"preview/index.html":  "<title>preview</title>",
		"logo.svg":            "<svg/>",
		"test/secret.js":      "console.log('test only')",
		"README.md":           "docs",
		"vendor/README":       "vendor docs",
		".hidden":             "x",
	})
	// serve from disk (UIDir): "no-store" in dev mode; the embedded path is covered by the fallback test
	e := newEnv(t, envOpts{web: func(c *Config) { c.UIDir = dir }})
	c := e.http("")
	type want struct {
		path, ct string
		status   int
	}
	for _, w := range []want{
		{"/", "text/html; charset=utf-8", 200},
		{"/index.html", "text/html; charset=utf-8", 200},
		{"/app.js", "text/javascript; charset=utf-8", 200},
		{"/style.css", "text/css; charset=utf-8", 200},
		{"/preview/runtime.mjs", "text/javascript; charset=utf-8", 200},
		{"/preview/guest.wasm", "application/wasm", 200},
		{"/preview/", "text/html; charset=utf-8", 200},
		{"/logo.svg", "image/svg+xml", 200},
		{"/jobs/abc", "text/html; charset=utf-8", 200}, // SPA fallback
		{"/workers", "text/html; charset=utf-8", 200},  // SPA fallback
		{"/missing.js", "", 404},                       // never an HTML page for an asset
		{"/missing.css", "", 404},
		{"/missing.wasm", "", 404},
		{"/test/secret.js", "", 404},
		{"/README.md", "", 404},
		{"/.hidden", "", 404},
	} {
		resp, body := c.get(w.path)
		if resp.StatusCode != w.status {
			t.Errorf("%s: %d, want %d", w.path, resp.StatusCode, w.status)
			continue
		}
		if w.ct != "" && resp.Header.Get("Content-Type") != w.ct {
			t.Errorf("%s: content type %q, want %q", w.path, resp.Header.Get("Content-Type"), w.ct)
		}
		if w.status == 404 && strings.Contains(string(body), "<script") {
			t.Errorf("%s: a 404 with a page", w.path)
		}
		if resp.Header.Get("Cross-Origin-Embedder-Policy") != "require-corp" {
			t.Errorf("%s lacks COEP", w.path)
		}
	}
	if _, body := c.get("/vendor/README"); strings.Contains(string(body), "vendor docs") {
		t.Error("vendor/README content served")
	}
	if resp, _ := c.do("POST", "/app.js", nil, nil); resp.StatusCode != 405 {
		t.Errorf("POST asset: %d", resp.StatusCode)
	}
}

func TestUICachingEmbeddedStyle(t *testing.T) {
	// Production mode (embedded FS) uses ETags and long lifetimes for hashed names; exercise the same
	// code with an in-memory handler.
	dir := writeUI(t, map[string]string{"index.html": "<title>i</title>", "app.3f2a9c1b.js": "x", "plain.js": "y"})
	u := uiHandler(dir)
	u.(*uiFiles).dev = false // behave like the embedded copy
	e := newEnv(t, envOpts{web: func(c *Config) { c.UIDir = dir }})
	e.web.ui = u
	e.web.routes()
	e.ts.Config.Handler = e.web.Handler()
	c := e.http("")
	for path, wantCC := range map[string]string{
		"/":                "no-cache",
		"/index.html":      "no-cache",
		"/plain.js":        "no-cache",
		"/app.3f2a9c1b.js": "public, max-age=31536000, immutable",
	} {
		resp, _ := c.get(path)
		if resp.Header.Get("Cache-Control") != wantCC {
			t.Errorf("%s: Cache-Control %q, want %q", path, resp.Header.Get("Cache-Control"), wantCC)
		}
		et := resp.Header.Get("ETag")
		if et == "" {
			t.Errorf("%s: no ETag", path)
			continue
		}
		resp, body := c.do("GET", path, nil, map[string]string{"If-None-Match": et})
		if resp.StatusCode != 304 || len(body) != 0 {
			t.Errorf("%s revalidation: %d", path, resp.StatusCode)
		}
	}
}
