// Command server is the test server of the browser preview runtime (WEB.md section 7). It serves
//
//	/preview/...                 the runtime's ES modules (internal/web/ui/preview, read from disk)
//	/test/...                    the test page and harness (internal/web/ui/preview/test/page)
//	/api/v1/jobs/{id}/preview    the preview description of a fake job (WEB.md section 4)
//	/blobs/{digest}              package and input blobs, with Range support
//
// with Cross-Origin-Opener-Policy / Cross-Origin-Embedder-Policy on every response (needed for
// SharedArrayBuffer), except for pages requested with ?coi=0 (to test the "not isolated" message).
//
//	go run ./internal/web/ui/preview/test/server -dir $OUT -addr 127.0.0.1:8099
//
// $OUT is produced by test/setup.sh (pkgs/*.tar, inputs/*, jobs.json). Nothing here writes anything.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type input struct {
	Path string `json:"path"`
	File string `json:"file"`
}

type job struct {
	Package    string            `json:"package"`
	Inputs     []input           `json:"inputs"`
	Args       []string          `json:"args"`
	Params     map[string]string `json:"params"`
	Limits     map[string]any    `json:"limits"`
	BadSHA     bool              `json:"bad_sha"`
	FakeInputs int64             `json:"fake_input_bytes"`
	Notes      []string          `json:"notes"`
}

type blob struct {
	path string
	size int64
	sha  string
}

type srv struct {
	dir     string
	preview string
	page    string
	jobs    map[string]job
	mu      sync.Mutex
	blobs   map[string]*blob // sha256 hex -> blob
}

func (s *srv) register(rel string) (*blob, error) {
	p := filepath.Join(s.dir, rel)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, b := range s.blobs {
		if b.path == p {
			return b, nil
		}
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return nil, err
	}
	b := &blob{path: p, size: n, sha: hex.EncodeToString(h.Sum(nil))}
	s.blobs[b.sha] = b
	return b, nil
}

func writeErr(w http.ResponseWriter, code int, ecode, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": ecode, "message": msg}})
}

func (s *srv) previewDesc(w http.ResponseWriter, r *http.Request, id string) {
	j, ok := s.jobs[id]
	if !ok {
		writeErr(w, 404, "not_found", "no such job: "+id)
		return
	}
	pb, err := s.register(j.Package)
	if err != nil {
		writeErr(w, 500, "internal", err.Error())
		return
	}
	sha := pb.sha
	if j.BadSHA {
		sha = strings.Repeat("0", 64)
	}
	var ins []map[string]any
	for _, in := range j.Inputs {
		b, err := s.register(in.File)
		if err != nil {
			writeErr(w, 500, "internal", err.Error())
			return
		}
		ins = append(ins, map[string]any{"path": in.Path, "url": "/blobs/" + b.sha, "size": b.size})
	}
	if j.FakeInputs > 0 {
		ins = append(ins, map[string]any{"path": "huge.bin", "url": "/blobs/huge", "size": j.FakeInputs})
	}
	args := j.Args
	if args == nil {
		args = []string{}
	}
	params := j.Params
	if params == nil {
		params = map[string]string{}
	}
	limits := map[string]any{}
	for k, v := range j.Limits {
		limits[k] = v
	}
	notes := j.Notes
	if notes == nil {
		notes = []string{"test server: fake job " + id}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]any{
		"package":     map[string]any{"url": "/blobs/" + pb.sha, "size": pb.size, "sha256": sha},
		"inputs":      ins,
		"args":        args,
		"params":      params,
		"limits":      limits,
		"abi_version": 1,
		"notes":       notes,
	})
}

func (s *srv) serveBlob(w http.ResponseWriter, r *http.Request, digest string) {
	digest = strings.TrimPrefix(digest, "sha256:")
	if digest == "huge" { // a zero-filled blob that is never stored (tests of the input cap)
		w.Header().Set("Content-Length", fmt.Sprint(int64(300<<20)))
		w.WriteHeader(200)
		zeros := make([]byte, 1<<20)
		for i := 0; i < 300; i++ {
			if _, err := w.Write(zeros); err != nil {
				return
			}
		}
		return
	}
	s.mu.Lock()
	b := s.blobs[digest]
	s.mu.Unlock()
	if b == nil {
		writeErr(w, 404, "not_found", "no such blob")
		return
	}
	f, err := os.Open(b.path)
	if err != nil {
		writeErr(w, 500, "internal", err.Error())
		return
	}
	defer f.Close()
	w.Header().Set("ETag", `"`+b.sha+`"`)
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, "", time.Time{}, f) // Range, Content-Length
}

func (s *srv) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/jobs/{id}/preview", func(w http.ResponseWriter, r *http.Request) { s.previewDesc(w, r, r.PathValue("id")) })
	mux.HandleFunc("/blobs/{digest}", func(w http.ResponseWriter, r *http.Request) { s.serveBlob(w, r, r.PathValue("digest")) })
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") })
	noCache := func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			h.ServeHTTP(w, r)
		})
	}
	mux.Handle("/preview/", http.StripPrefix("/preview/", noCache(http.FileServer(http.Dir(s.preview)))))
	mux.Handle("/test/", http.StripPrefix("/test/", noCache(http.FileServer(http.Dir(s.page)))))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("coi") != "0" {
			w.Header().Set("Cross-Origin-Opener-Policy", "same-origin")
			w.Header().Set("Cross-Origin-Embedder-Policy", "require-corp")
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		mux.ServeHTTP(w, r)
	})
}

func main() {
	dir := flag.String("dir", "", "directory made by test/setup.sh (pkgs/, inputs/, jobs.json)")
	addr := flag.String("addr", "127.0.0.1:8099", "listen address")
	preview := flag.String("preview", "internal/web/ui/preview", "the runtime's source directory")
	flag.Parse()
	if *dir == "" {
		log.Fatal("usage: server -dir OUT [-addr 127.0.0.1:8099] [-preview internal/web/ui/preview]")
	}
	s := &srv{dir: *dir, preview: *preview, page: filepath.Join(*preview, "test", "page"), jobs: map[string]job{}, blobs: map[string]*blob{}}
	b, err := os.ReadFile(filepath.Join(*dir, "jobs.json"))
	if err != nil {
		log.Fatal(err)
	}
	if err := json.Unmarshal(b, &s.jobs); err != nil {
		log.Fatal(err)
	}
	log.Printf("serving %d fake jobs from %s on http://%s/test/", len(s.jobs), *dir, *addr)
	log.Fatal(http.ListenAndServe(*addr, s.handler()))
}
