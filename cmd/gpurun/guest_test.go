package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"gpurun/internal/pkg"
)

// guestSrc is a wasip1 guest: it heartbeats, reads /in, writes /out, and misbehaves on request.
// Last argument selects a mode: "" (normal), "sleep" (heartbeats until cancelled), "fail" (exit 3).
const guestSrc = `package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

//go:wasmimport gpu heartbeat
func heartbeat(step, total int64) uint32

func main() {
	mode := ""
	if len(os.Args) > 1 {
		mode = os.Args[len(os.Args)-1]
	}
	heartbeat(1, 3)
	fmt.Println("hello from guest", os.Args[1:])
	fmt.Fprintln(os.Stderr, "guest stderr line")
	var spec struct {
		JobID  string            ` + "`json:\"job_id\"`" + `
		Params map[string]string ` + "`json:\"params\"`" + `
		Inputs []string          ` + "`json:\"inputs\"`" + `
	}
	b, err := os.ReadFile("/job/spec.json")
	if err != nil {
		fmt.Println("no spec:", err)
		os.Exit(9)
	}
	json.Unmarshal(b, &spec)
	in, _ := os.ReadFile("/in/greeting.txt")
	os.MkdirAll("/out/sub", 0o755)
	os.WriteFile("/out/result.txt", []byte(strings.ToUpper(string(in))+"|"+spec.Params["who"]+"|"+spec.JobID), 0o644)
	os.WriteFile("/out/sub/inputs.txt", []byte(strings.Join(spec.Inputs, ",")), 0o644)
	heartbeat(2, 3)
	switch mode {
	case "fail":
		os.WriteFile("/out/partial.txt", []byte("p"), 0o644)
		os.Exit(3)
	case "sleep":
		for i := int64(0); ; i++ {
			heartbeat(i, 0)
			time.Sleep(20 * time.Millisecond)
		}
	}
	heartbeat(3, 3)
}
`

// slotCPUGuest imports nothing from the gpu module, so it runs on a job without a GPU slot. It
// copies /node/info.json to /out/node.json, then sleeps the number of milliseconds in its last arg.
const slotCPUGuest = `package main

import (
	"os"
	"strconv"
	"time"
)

func main() {
	n, _ := strconv.Atoi(os.Args[len(os.Args)-1])
	b, _ := os.ReadFile("/node/info.json")
	os.WriteFile("/out/node.json", b, 0o644)
	for end := time.Now().Add(time.Duration(n) * time.Millisecond); time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
}
`

// slotGPUGuest is the same but imports the gpu module (so submit marks the job as needing a GPU
// slot) and drives the device while it sleeps.
const slotGPUGuest = `package main

import (
	"os"
	"strconv"
	"time"
)

//go:wasmimport gpu heartbeat
func heartbeat(step, total int64) uint32

//go:wasmimport gpu buffer_create
func bufferCreate(size int64, usage int32) uint32

//go:wasmimport gpu buffer_destroy
func bufferDestroy(h uint32) uint32

func main() {
	n, _ := strconv.Atoi(os.Args[len(os.Args)-1])
	b, _ := os.ReadFile("/node/info.json")
	os.WriteFile("/out/node.json", b, 0o644)
	end := time.Now().Add(time.Duration(n) * time.Millisecond)
	for time.Now().Before(end) {
		h := bufferCreate(64, 0)
		heartbeat(0, 0)
		bufferDestroy(h)
		time.Sleep(5 * time.Millisecond)
	}
}
`

var (
	guestOnce sync.Once
	guestTar  string
	guestErr  string

	slotGuestMu   sync.Mutex
	slotGuestTars = map[string]string{}
)

// slotGuestPackage builds (once per test binary) a slot-test guest and returns its package tar.
func slotGuestPackage(t *testing.T, name, src string) string {
	t.Helper()
	slotGuestMu.Lock()
	defer slotGuestMu.Unlock()
	if p, ok := slotGuestTars[name]; ok {
		return p
	}
	work, err := os.MkdirTemp("", "gpurun-slotguest-*")
	if err != nil {
		t.Fatal(err)
	}
	srcDir, pk := filepath.Join(work, "src"), filepath.Join(work, "pkg")
	os.MkdirAll(srcDir, 0o755)
	os.MkdirAll(pk, 0o755)
	os.WriteFile(filepath.Join(srcDir, "main.go"), []byte(src), 0o644)
	os.WriteFile(filepath.Join(pk, "manifest.json"), []byte(`{"name":"`+name+`","version":"1","entry":"main.wasm"}`), 0o644)
	cache := os.Getenv("GOCACHE")
	if cache == "" {
		cache = filepath.Join(os.TempDir(), "gocache")
	}
	cmd := exec.Command("go", "build", "-o", filepath.Join(pk, "main.wasm"), filepath.Join(srcDir, "main.go"))
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "GOCACHE="+cache, "CGO_ENABLED=0", "GOFLAGS=-mod=mod")
	cmd.Dir = srcDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skip("cannot build wasip1 guest: " + err.Error() + "\n" + string(out))
	}
	tar := filepath.Join(work, name+".tar")
	if err := pkg.Pack(pk, tar); err != nil {
		t.Fatal(err)
	}
	slotGuestTars[name] = tar
	return tar
}

// guestPackage builds (once per test binary) the test guest and returns the path of its package tar.
func guestPackage(t *testing.T) string {
	t.Helper()
	guestOnce.Do(func() {
		work, err := os.MkdirTemp("", "gpurun-guest-*")
		if err != nil {
			guestErr = err.Error()
			return
		}
		src := filepath.Join(work, "src")
		os.MkdirAll(src, 0o755)
		os.WriteFile(filepath.Join(src, "main.go"), []byte(guestSrc), 0o644)
		pk := filepath.Join(work, "pkg")
		os.MkdirAll(pk, 0o755)
		os.WriteFile(filepath.Join(pk, "manifest.json"), []byte(`{"name":"testguest","version":"1","entry":"main.wasm","limits":{"heartbeat_timeout_seconds":30}}`), 0o644)
		cache := os.Getenv("GOCACHE")
		if cache == "" {
			cache = filepath.Join(os.TempDir(), "gocache")
		}
		cmd := exec.Command("go", "build", "-o", filepath.Join(pk, "main.wasm"), filepath.Join(src, "main.go"))
		cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "GOCACHE="+cache, "CGO_ENABLED=0", "GOFLAGS=-mod=mod")
		cmd.Dir = src
		if out, err := cmd.CombinedOutput(); err != nil {
			guestErr = "cannot build wasip1 guest: " + err.Error() + "\n" + string(out)
			return
		}
		guestTar = filepath.Join(work, "guest.tar")
		if err := pkg.Pack(pk, guestTar); err != nil {
			guestErr = err.Error()
		}
	})
	if guestErr != "" {
		t.Skip(guestErr)
	}
	return guestTar
}
