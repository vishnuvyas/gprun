package runner

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gpurun/internal/pkg"
)

const guestSrc = `package main

import (
	"fmt"
	"os"
	"strconv"
	"time"
)

func main() {
	fmt.Println("args:", os.Args)
	b, err := os.ReadFile("/pkg/data/hello.txt")
	if err != nil {
		fmt.Fprintln(os.Stderr, "read error:", err)
		os.Exit(7)
	}
	fmt.Print("file: ", string(b))
	if _, err := os.ReadFile("/etc/passwd"); err == nil {
		fmt.Println("HOST FS VISIBLE")
		os.Exit(8)
	}
	if err := os.WriteFile("/pkg/x", []byte("x"), 0o644); err == nil {
		fmt.Println("PKG WRITABLE")
		os.Exit(9)
	}
	if len(os.Args) > 1 {
		switch os.Args[len(os.Args)-1] {
		case "sleep":
			for {
				time.Sleep(10 * time.Millisecond)
			}
		case "spin":
			for {
			}
		}
		if n, err := strconv.Atoi(os.Args[len(os.Args)-1]); err == nil {
			os.Exit(n)
		}
	}
}
`

func buildPackage(t *testing.T, manifest string) *pkg.Package {
	t.Helper()
	work := t.TempDir()
	src := filepath.Join(t.TempDir(), "main.go")
	os.WriteFile(src, []byte(guestSrc), 0o644)
	os.MkdirAll(filepath.Join(work, "data"), 0o755)
	os.WriteFile(filepath.Join(work, "data", "hello.txt"), []byte("hello\n"), 0o644)
	os.WriteFile(filepath.Join(work, "manifest.json"), []byte(manifest), 0o644)
	cache := os.Getenv("GOCACHE")
	if cache == "" {
		cache = filepath.Join(os.TempDir(), "gocache")
	}
	cmd := exec.Command("go", "build", "-o", filepath.Join(work, "main.wasm"), src)
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "GOCACHE="+cache, "CGO_ENABLED=0", "GOFLAGS=-mod=mod")
	cmd.Dir = filepath.Dir(src)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("cannot build wasip1 guest: %v\n%s", err, out)
	}
	tarPath := filepath.Join(t.TempDir(), "p.tar")
	if err := pkg.Pack(work, tarPath); err != nil {
		t.Fatal(err)
	}
	p, err := pkg.Read(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRunHelloWorld(t *testing.T) {
	p := buildPackage(t, `{"name":"hello","entry":"main.wasm","args":["a","b"],"limits":{"timeout_seconds":20}}`)

	run := func(extra ...string) (int, string, string, error) {
		var so, se bytes.Buffer
		code, err := RunPackage(context.Background(), p, nil, &so, &se, extra)
		return code, so.String(), se.String(), err
	}

	code, out, errs, err := run("c")
	if err != nil || code != 0 {
		t.Fatalf("code=%d err=%v stdout=%q stderr=%q", code, err, out, errs)
	}
	if !strings.Contains(out, "args: [hello a b c]") || !strings.Contains(out, "file: hello\n") {
		t.Fatalf("stdout = %q", out)
	}

	code, out, _, err = run("42")
	if err != nil || code != 42 {
		t.Fatalf("exit code: code=%d err=%v out=%q", code, err, out)
	}

	// Timeout -> 124.
	p.Manifest.Limits.TimeoutSeconds = 1
	code, _, _, err = run("spin")
	if code != 124 || err == nil {
		t.Fatalf("timeout: code=%d err=%v", code, err)
	}
	code, _, _, err = run("sleep")
	if code != 124 {
		t.Fatalf("sleep timeout: code=%d err=%v", code, err)
	}
}
