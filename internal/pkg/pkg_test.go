package pkg

import (
	"archive/tar"
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for n, c := range files {
		p := filepath.Join(dir, filepath.FromSlash(n))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

const goodManifest = `{"name":"demo","version":"0.1.0","entry":"main.wasm","args":["-n","3"]}`

func TestRoundtrip(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"manifest.json":      goodManifest,
		"main.wasm":          "\x00asm",
		"shaders/a.wgsl":     "fn a(){}",
		"shaders/sub/b.wgsl": "fn b(){}",
	})
	out := filepath.Join(t.TempDir(), "o.tar")
	if err := Pack(dir, out); err != nil {
		t.Fatal(err)
	}
	p, err := Read(out)
	if err != nil {
		t.Fatal(err)
	}
	if p.Manifest.Name != "demo" || string(p.Wasm) != "\x00asm" {
		t.Fatalf("bad package: %+v", p.Manifest)
	}
	want := []string{"main.wasm", "manifest.json", "shaders/a.wgsl", "shaders/sub/b.wgsl"}
	if strings.Join(p.Files, ",") != strings.Join(want, ",") {
		t.Fatalf("files = %v", p.Files)
	}
	b, err := fs.ReadFile(p.FS, "shaders/sub/b.wgsl")
	if err != nil || string(b) != "fn b(){}" {
		t.Fatalf("ReadFile: %q %v", b, err)
	}
	ents, err := fs.ReadDir(p.FS, "shaders")
	if err != nil || len(ents) != 2 || ents[0].Name() != "a.wgsl" || ents[1].Name() != "sub" || !ents[1].IsDir() {
		t.Fatalf("ReadDir: %v %v", ents, err)
	}
	root, _ := fs.ReadDir(p.FS, ".")
	if len(root) != 3 {
		t.Fatalf("root = %v", root)
	}
	st, err := fs.Stat(p.FS, "shaders/a.wgsl")
	if err != nil || st.Size() != 8 || st.IsDir() {
		t.Fatalf("Stat: %v %v", st, err)
	}
	if _, err := fs.Stat(p.FS, "nope"); err == nil {
		t.Fatal("expected not exist")
	}
	if err := fs.WalkDir(p.FS, ".", func(string, fs.DirEntry, error) error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestDeterministic(t *testing.T) {
	dir := writeTree(t, map[string]string{"manifest.json": goodManifest, "main.wasm": "x", "z/a": "1", "a/z": "2"})
	o1, o2 := filepath.Join(t.TempDir(), "1.tar"), filepath.Join(t.TempDir(), "2.tar")
	if err := Pack(dir, o1); err != nil {
		t.Fatal(err)
	}
	os.Chtimes(filepath.Join(dir, "main.wasm"), testTime(), testTime())
	if err := Pack(dir, o2); err != nil {
		t.Fatal(err)
	}
	a, _ := os.ReadFile(o1)
	b, _ := os.ReadFile(o2)
	if !bytes.Equal(a, b) {
		t.Fatal("pack not deterministic")
	}
}

func TestManifestDefaults(t *testing.T) {
	m, err := ParseManifest([]byte(`{"name":"x","entry":"m.wasm"}`))
	if err != nil {
		t.Fatal(err)
	}
	if m.Limits.MaxMemoryPages != 16384 || m.Limits.TimeoutSeconds != 0 {
		t.Fatalf("limits = %+v", m.Limits)
	}
	m, _ = ParseManifest([]byte(`{"name":"x","entry":"m.wasm","limits":{"timeout_seconds":5}}`))
	if m.Limits.MaxMemoryPages != 16384 || m.Limits.TimeoutSeconds != 5 {
		t.Fatalf("limits = %+v", m.Limits)
	}
	for _, bad := range []string{`{}`, `{"name":"x"}`, `{"entry":"a"}`, `{"name":"x","entry":"../a"}`, `{"name":"x","entry":"/a"}`, `{"name":"x","entry":"a","limits":{"max_memory_pages":-1}}`, `{"name":"x","entry":"a","limits":{"max_memory_pages":70000}}`, `nope`} {
		if _, err := ParseManifest([]byte(bad)); err == nil {
			t.Errorf("expected error for %s", bad)
		}
	}
}

func TestPackValidation(t *testing.T) {
	out := filepath.Join(t.TempDir(), "o.tar")
	if err := Pack(writeTree(t, map[string]string{"main.wasm": "x"}), out); err == nil {
		t.Error("missing manifest accepted")
	}
	if err := Pack(writeTree(t, map[string]string{"manifest.json": goodManifest}), out); err == nil {
		t.Error("missing entry accepted")
	}
	dir := writeTree(t, map[string]string{"manifest.json": goodManifest, "main.wasm": "x"})
	if err := os.Symlink("main.wasm", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := Pack(dir, out); err == nil {
		t.Error("symlink accepted")
	}
}

type ent struct {
	h    tar.Header
	data string
}

func mkTar(t *testing.T, ents ...ent) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, e := range ents {
		h := e.h
		if h.Typeflag == 0 {
			h.Typeflag = tar.TypeReg
		}
		if h.Typeflag == tar.TypeReg {
			h.Size = int64(len(e.data))
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			tw.Write([]byte(e.data))
		}
	}
	tw.Close()
	return b.Bytes()
}

func TestMaliciousTars(t *testing.T) {
	good := []ent{{h: tar.Header{Name: "manifest.json"}, data: goodManifest}, {h: tar.Header{Name: "main.wasm"}, data: "x"}}
	if _, err := ReadFrom(bytes.NewReader(mkTar(t, good...))); err != nil {
		t.Fatalf("good tar rejected: %v", err)
	}
	cases := map[string][]ent{
		"traversal":    {{h: tar.Header{Name: "../evil"}, data: "x"}},
		"traversal2":   {{h: tar.Header{Name: "a/../../evil"}, data: "x"}},
		"absolute":     {{h: tar.Header{Name: "/etc/passwd"}, data: "x"}},
		"symlink":      {{h: tar.Header{Name: "l", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}}},
		"hardlink":     {{h: tar.Header{Name: "l", Typeflag: tar.TypeLink, Linkname: "main.wasm"}}},
		"fifo":         {{h: tar.Header{Name: "f", Typeflag: tar.TypeFifo}}},
		"chardev":      {{h: tar.Header{Name: "c", Typeflag: tar.TypeChar}}},
		"backslash":    {{h: tar.Header{Name: `a\..\b`}, data: "x"}},
		"duplicate":    {{h: tar.Header{Name: "a"}, data: "1"}, {h: tar.Header{Name: "a"}, data: "2"}},
		"file-as-dir":  {{h: tar.Header{Name: "a"}, data: "1"}, {h: tar.Header{Name: "a/b"}, data: "2"}},
		"no-manifest":  {{h: tar.Header{Name: "main.wasm"}, data: "x"}},
		"no-entry":     {{h: tar.Header{Name: "manifest.json"}, data: goodManifest}},
		"bad-manifest": {{h: tar.Header{Name: "manifest.json"}, data: "{"}},
	}
	for name, ents := range cases {
		all := ents
		if name != "no-manifest" && name != "no-entry" && name != "bad-manifest" {
			all = append(append([]ent{}, good...), ents...)
		}
		if _, err := ReadFrom(bytes.NewReader(mkTar(t, all...))); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	if _, err := ReadFrom(strings.NewReader("this is not a tar file at all, really not" + strings.Repeat("x", 600))); err == nil {
		t.Error("garbage accepted")
	}
	// Oversized declared size is rejected before allocating.
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	tw.WriteHeader(&tar.Header{Name: "big", Typeflag: tar.TypeReg, Size: MaxTotalSize + 1})
	if _, err := ReadFrom(&b); err == nil {
		t.Error("oversized accepted")
	}
}
