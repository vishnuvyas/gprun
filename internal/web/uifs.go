package web

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"net/http"
	"os"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"
)

// The UI is a set of static files embedded into the binary (no build step): internal/web/ui, owned
// by the UI streams; this file only serves it. Only the served files are embedded: ui/test (test scripts, fixture server and
// screenshots, several MB) and ui/preview/test stay out of the binary.
//
//go:embed ui/index.html ui/README.md ui/css ui/js ui/vendor ui/preview/*.js
var uiEmbed embed.FS

var mimeTypes = map[string]string{
	".html": "text/html; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".mjs": "text/javascript; charset=utf-8",
	".css": "text/css; charset=utf-8", ".json": "application/json; charset=utf-8", ".wasm": "application/wasm",
	".svg": "image/svg+xml", ".png": "image/png", ".ico": "image/x-icon", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
	".woff2": "font/woff2", ".woff": "font/woff", ".txt": "text/plain; charset=utf-8", ".map": "application/json; charset=utf-8",
	".webmanifest": "application/manifest+json", ".wgsl": "text/plain; charset=utf-8",
}

// hashedName matches names with a content hash segment (app.3f2a9c1b.js): safe to cache forever.
var hashedName = regexp.MustCompile(`\.[0-9a-f]{8,}\.[A-Za-z0-9]+$`)

// fallbackIndex is shown when the UI has no index.html yet. No inline script or style: the CSP forbids both.
const fallbackIndex = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>gpurun</title></head>
<body><main><h1>gpurun</h1>
<p>The dashboard UI is not part of this build. The API is available: <a href="/api/v1/summary">/api/v1/summary</a>.</p>
</main></body></html>
`

type uiFiles struct {
	fsys fs.FS
	mu   sync.Mutex
	etag map[string]string
	dev  bool // served from disk: no ETag cache
}

func uiHandler(dir string) http.Handler {
	u := &uiFiles{etag: map[string]string{}}
	if dir != "" {
		u.fsys, u.dev = os.DirFS(dir), true
	} else if sub, err := fs.Sub(uiEmbed, "ui"); err == nil {
		u.fsys = sub
	} else {
		u.fsys = uiEmbed
	}
	return u
}

// hidden paths are embedded (the UI streams keep tests and docs next to the code) but never served.
func hidden(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == "test" || seg == "tests" || strings.HasPrefix(strings.ToLower(seg), "readme") || strings.HasPrefix(seg, ".") {
			return true
		}
	}
	return false
}

func (u *uiFiles) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	p := path.Clean("/" + r.URL.Path)
	name := strings.TrimPrefix(p, "/")
	if name == "" || strings.HasSuffix(r.URL.Path, "/") && u.isDir(name) {
		name = path.Join(name, "index.html")
	}
	if !hidden(name) {
		if b, ok := u.read(name); ok {
			u.serve(w, r, name, b)
			return
		}
	}
	// Single-page app: any other path that does not look like a file gets the index (hash routes
	// handle the rest in the browser). A missing .js/.css/.wasm must stay a 404, never an HTML page.
	if ext := path.Ext(name); ext == "" || ext == ".html" {
		if b, ok := u.read("index.html"); ok {
			u.serve(w, r, "index.html", b)
			return
		}
		u.serve(w, r, "index.html", []byte(fallbackIndex))
		return
	}
	http.NotFound(w, r)
}

func (u *uiFiles) isDir(name string) bool {
	st, err := fs.Stat(u.fsys, name)
	return err == nil && st.IsDir()
}

func (u *uiFiles) read(name string) ([]byte, bool) {
	st, err := fs.Stat(u.fsys, name)
	if err != nil || st.IsDir() {
		return nil, false
	}
	b, err := fs.ReadFile(u.fsys, name)
	return b, err == nil
}

func (u *uiFiles) serve(w http.ResponseWriter, r *http.Request, name string, b []byte) {
	h := w.Header()
	ct := mimeTypes[strings.ToLower(path.Ext(name))]
	if ct == "" {
		ct = "application/octet-stream"
	}
	h.Set("Content-Type", ct)
	switch {
	case u.dev:
		h.Set("Cache-Control", "no-store")
	case hashedName.MatchString(name):
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	default:
		h.Set("Cache-Control", "no-cache") // index and unhashed assets: always revalidate (ETag)
	}
	if !u.dev {
		u.mu.Lock()
		et, ok := u.etag[name+"/"+itoa(len(b))]
		if !ok {
			sum := sha256.Sum256(b)
			et = `"` + hex.EncodeToString(sum[:8]) + `"`
			u.etag[name+"/"+itoa(len(b))] = et
		}
		u.mu.Unlock()
		h.Set("ETag", et)
	}
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
}
