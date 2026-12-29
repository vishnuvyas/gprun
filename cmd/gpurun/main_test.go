package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRealMainPackInfo(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(`{"name":"i","version":"1","entry":"m.wasm"}`), 0o644)
	os.WriteFile(filepath.Join(dir, "m.wasm"), []byte("x"), 0o644)
	out := filepath.Join(t.TempDir(), "i.tar")
	var so, se bytes.Buffer
	if c := realMain([]string{"pack", dir, out}, &so, &se); c != 0 {
		t.Fatalf("pack: %d %s", c, se.String())
	}
	so.Reset()
	if c := realMain([]string{"info", out}, &so, &se); c != 0 || !strings.Contains(so.String(), "m.wasm (1 bytes)") || !strings.Contains(so.String(), "timeout_seconds=0 (unlimited)") {
		t.Fatalf("info: %d %q %s", c, so.String(), se.String())
	}
	se.Reset()
	if c := realMain([]string{"info", "/nonexistent.tar"}, &so, &se); c != 1 || strings.Contains(se.String(), "goroutine") {
		t.Fatalf("info missing: %d %q", c, se.String())
	}
	if c := realMain([]string{"bogus"}, &so, &se); c != 2 {
		t.Fatalf("bogus: %d", c)
	}
}
