package main

import (
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gpurun/internal/pkg"
)

// lazyGuestSrc reads byte ranges ("off:len" arguments) of /in/big, checks them against the position
// stamps the test wrote into the file (every 64 KiB the file holds the 8-byte big-endian number
// block+1; all else is zero), and reports. "sleep=MS" first waits so the test can observe that the
// job is running before any bulk transfer.
const lazyGuestSrc = `package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

//go:wasmimport gpu heartbeat
func heartbeat(step, total int64) uint32

func at(i uint64) byte {
	if j := i % 65536; j < 8 {
		return byte((i/65536 + 1) >> (8 * (7 - j)))
	}
	return 0
}

func main() {
	f, err := os.Open("/in/big")
	if err != nil {
		fmt.Println("open:", err)
		os.Exit(2)
	}
	st, _ := f.Stat()
	fmt.Printf("lazy-guest started: /in/big is %d bytes\n", st.Size())
	heartbeat(0, 1)
	reads, bad := 0, 0
	for _, a := range os.Args[1:] {
		if ms, ok := strings.CutPrefix(a, "sleep="); ok {
			n, _ := strconv.Atoi(ms)
			for end := time.Now().Add(time.Duration(n) * time.Millisecond); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
				heartbeat(0, 1)
			}
			continue
		}
		var off, n int
		fmt.Sscanf(a, "%d:%d", &off, &n)
		buf := make([]byte, n)
		got, err := f.ReadAt(buf, int64(off))
		if err != nil && got < n && err.Error() != "EOF" {
			fmt.Println("read error:", err)
			os.Exit(5)
		}
		for j := 0; j < got; j++ {
			if buf[j] != at(uint64(off+j)) {
				bad++
			}
		}
		reads++
	}
	fmt.Printf("reads=%d bad=%d\n", reads, bad)
	os.WriteFile("/out/result.txt", []byte(fmt.Sprintf("size=%d reads=%d bad=%d", st.Size(), reads, bad)), 0o644)
}
`

var (
	lazyGuestOnce sync.Once
	lazyGuestTar  string
	lazyGuestErr  string
)

func lazyGuestPackage(t *testing.T) string {
	t.Helper()
	lazyGuestOnce.Do(func() {
		work, err := os.MkdirTemp("", "gpurun-lazyguest-*")
		if err != nil {
			lazyGuestErr = err.Error()
			return
		}
		src := filepath.Join(work, "src")
		os.MkdirAll(src, 0o755)
		os.WriteFile(filepath.Join(src, "main.go"), []byte(lazyGuestSrc), 0o644)
		pk := filepath.Join(work, "pkg")
		os.MkdirAll(pk, 0o755)
		os.WriteFile(filepath.Join(pk, "manifest.json"), []byte(`{"name":"lazyguest","version":"1","entry":"main.wasm","limits":{"heartbeat_timeout_seconds":60}}`), 0o644)
		cache := os.Getenv("GOCACHE")
		if cache == "" {
			cache = filepath.Join(os.TempDir(), "gocache")
		}
		cmd := exec.Command("go", "build", "-o", filepath.Join(pk, "main.wasm"), filepath.Join(src, "main.go"))
		cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "GOCACHE="+cache, "CGO_ENABLED=0", "GOFLAGS=-mod=mod")
		cmd.Dir = src
		if out, err := cmd.CombinedOutput(); err != nil {
			lazyGuestErr = "cannot build wasip1 guest: " + err.Error() + "\n" + string(out)
			return
		}
		lazyGuestTar = filepath.Join(work, "guest.tar")
		if err := pkg.Pack(pk, lazyGuestTar); err != nil {
			lazyGuestErr = err.Error()
		}
	})
	if lazyGuestErr != "" {
		t.Skip(lazyGuestErr)
	}
	return lazyGuestTar
}

// stampedFile creates a sparse file of `size` bytes whose only non-zero bytes are the position
// stamps (see lazyGuestSrc): content that depends on position, cheap to create.
func stampedFile(t *testing.T, dir string, size int64) string {
	t.Helper()
	p := filepath.Join(dir, "big.bin")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	var b [8]byte
	for off := int64(0); off < size; off += 65536 {
		binary.BigEndian.PutUint64(b[:], uint64(off/65536+1))
		if _, err := f.WriteAt(b[:], off); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

// A ~256 MiB lazy input of which the guest reads a few ranges: the job starts before any bulk
// transfer, only the touched blocks cross the wire, the content is right, and a second job
// re-using one block transfers only the new one.
func TestE2ELazyInput(t *testing.T) {
	tar := lazyGuestPackage(t)
	const size = 256 << 20
	const block = 4 << 20
	big := stampedFile(t, t.TempDir(), size)
	env := startE2E(t, true)
	work := t.TempDir()
	pkgInfo, _ := os.Stat(tar)
	pkgBytes := uint64(pkgInfo.Size())

	submit := func(args ...string) string {
		t.Helper()
		a := append([]string{"submit", tar, "--input-lazy", "big=" + big, "--"}, args...)
		code, so, se := env.cli(t, a[0], a[1:]...)
		if code != 0 {
			t.Fatalf("submit: %d\n%s\n%s", code, so, se)
		}
		return strings.TrimSpace(strings.Split(so, "\n")[0])
	}
	waitDone := func(id string) {
		t.Helper()
		code, so, se := env.cli(t, "jobs", "watch", id)
		if code != 0 {
			t.Fatalf("watch: %d\n%s\n%s", code, so, se)
		}
	}
	fetch := func(id, name string) string {
		t.Helper()
		dir := filepath.Join(work, name)
		if code, so, se := env.cli(t, "jobs", "fetch", id, "--out", dir); code != 0 {
			t.Fatalf("fetch: %d %s %s", code, so, se)
		}
		b, _ := os.ReadFile(filepath.Join(dir, "result.txt"))
		return string(b)
	}

	// ---- job 1: sleeps 2 s before touching the file; we look at the server meanwhile ----
	id1 := submit("sleep=2500", "1048593:70000", "104857600:1048576", "209715205:10", fmt.Sprintf("%d:100", size-100))
	deadline := time.Now().Add(120 * time.Second)
	for {
		code, so, _ := env.cli(t, "jobs", "get", id1)
		if code == 0 && strings.Contains(so, "RUNNING") {
			break
		}
		if code == 0 && (strings.Contains(so, "SUCCEEDED") || strings.Contains(so, "FAILED")) {
			t.Fatalf("job finished before the check:\n%s", so)
		}
		if time.Now().After(deadline) {
			t.Fatalf("job never ran:\n%s", so)
		}
		time.Sleep(50 * time.Millisecond)
	}
	st := env.srv.BlobStats()
	if st.RangeGets != 0 || st.BytesSent > pkgBytes+1<<20 {
		t.Fatalf("job is RUNNING but bulk transfer already happened: %+v (package %d bytes)", st, pkgBytes)
	}
	waitDone(id1)
	st = env.srv.BlobStats() // before fetching the output (that is a Get too)
	if got := fetch(id1, "o1"); got != fmt.Sprintf("size=%d reads=4 bad=0", size) {
		t.Fatalf("result 1: %q", got)
	}
	lazy1 := st.BytesSent - pkgBytes
	if st.RangeGets < 3 || st.RangeGets > 5 || lazy1 != 4*block {
		t.Errorf("job 1 transferred %d bytes in %d range gets (stats %+v); want exactly 4 blocks of %d", lazy1, st.RangeGets, st, block)
	}
	if lazy1*10 > size {
		t.Errorf("transferred %d of %d bytes: not lazy", lazy1, size)
	}
	t.Logf("job 1: guest read 4 ranges of a %d MiB file; %d bytes (%.1f%%) crossed the wire in %d range gets", size>>20, lazy1, 100*float64(lazy1)/size, st.RangeGets)

	code, so, _ := env.cli(t, "jobs", "get", id1)
	if code != 0 || !strings.Contains(so, "input sources:") || !strings.Contains(so, "lazy") || !strings.Contains(so, "fetched 16.0 MiB in 4/64 blocks") ||
		!strings.Contains(so, "(final)") || !strings.Contains(so, "1 lazy") {
		t.Errorf("jobs get:\n%s", so)
	}

	// ---- job 2: block 25 again (cached), block 30 new: one block moves ----
	before := env.srv.BlobStats()
	id2 := submit("104857700:100", fmt.Sprintf("%d:100", 30*block+5))
	waitDone(id2)
	after := env.srv.BlobStats()
	if got := fetch(id2, "o2"); got != fmt.Sprintf("size=%d reads=2 bad=0", size) {
		t.Fatalf("result 2: %q", got)
	}
	if moved := after.BytesSent - before.BytesSent; moved != block {
		t.Errorf("job 2 transferred %d bytes, want exactly one new block (%d)", moved, block)
	}
	t.Logf("job 2: re-read a cached block and one new block: %d bytes transferred", after.BytesSent-before.BytesSent)
	if _, so, _ := env.cli(t, "jobs", "get", id2); !strings.Contains(so, "1 cache-hit") {
		t.Errorf("jobs get 2:\n%s", so)
	}
}

// --no-lazy and --lazy on the CLI: usage errors and spec contents.
func TestSubmitLazyFlags(t *testing.T) {
	var se strings.Builder
	for _, tc := range []struct {
		args []string
		bad  string
	}{
		{[]string{"--lazy", "--no-lazy", "p.tar"}, "exclude each other"},
		{[]string{"--no-lazy", "--input-lazy", "x=/dev/null", "p.tar"}, "contradicts"},
	} {
		se.Reset()
		o, code := parseSubmit(append([]string{"--server", "h:1"}, tc.args...), &se)
		if o != nil || code != 2 || !strings.Contains(se.String(), tc.bad) {
			t.Errorf("%v: code %d %q", tc.args, code, se.String())
		}
	}
	f := writeFile(t, t.TempDir(), "a.bin", "x")
	o, code := parseSubmit([]string{"--server", "h:1", "--input", "a=" + f, "--input-lazy", "b=" + f, "p.tar"}, &se)
	if o == nil {
		t.Fatalf("parse: %d %s", code, se.String())
	}
	ins, _, err := expandInputs(o)
	if err != nil || len(ins) != 2 || ins[0].Lazy != 0 || ins[1].Lazy != 1 {
		t.Fatalf("inputs: %+v %v", ins, err)
	}
	for _, c := range []struct {
		flag string
		want int32
	}{{"--lazy", 1}, {"--no-lazy", 2}} {
		o, _ = parseSubmit([]string{"--server", "h:1", "--input", "a=" + f, c.flag, "p.tar"}, &se)
		if ins, _, err = expandInputs(o); err != nil || int32(ins[0].Lazy) != c.want {
			t.Errorf("%s: %+v %v", c.flag, ins, err)
		}
	}
}

func TestClientLazyFlags(t *testing.T) {
	var se strings.Builder
	o, code := parseClient([]string{"--server", "h:1", "--insecure", "--lazy-min-size", "1GiB", "--lazy-block-size", "8MiB", "--lazy-parallel", "6",
		"--lazy-readahead", "0", "--lazy-fill", "--lazy-stall-timeout", "30s", "--no-lazy"}, &se)
	if o == nil {
		t.Fatalf("%d %s", code, se.String())
	}
	c := o.cfg
	if c.LazyMinSize != 1<<30 || c.LazyBlockSize != 8<<20 || c.LazyParallel != 6 || c.LazyReadAhead != -1 || !c.LazyFill ||
		c.LazyStallTimeout != 30*time.Second || !c.NoLazy {
		t.Errorf("config: %+v", c)
	}
	for _, bad := range [][]string{{"--lazy-block-size", "1500000"}, {"--lazy-parallel", "0"}, {"--lazy-stall-timeout", "0"}} {
		se.Reset()
		if o, code := parseClient(append([]string{"--server", "h:1", "--insecure"}, bad...), &se); o != nil || code != 2 {
			t.Errorf("%v accepted", bad)
		}
	}
	o, _ = parseClient([]string{"--server", "h:1", "--insecure"}, &se)
	if o.cfg.LazyMinSize != 0 || o.cfg.LazyReadAhead != 16<<20 || o.cfg.LazyBlockSize != 4<<20 || o.cfg.NoLazy {
		t.Errorf("defaults: %+v", o.cfg)
	}
}
