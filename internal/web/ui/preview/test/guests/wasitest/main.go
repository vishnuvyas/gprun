// wasitest: exercises the filesystem and WASI surface of the guest (args, mounts, read-only mounts,
// create/append/seek/truncate/rename/remove/readdir/stat, clocks, sleep, big files). It prints only
// deterministic lines so that the native host (wazero) and the browser shim can be compared line by line.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

func check(name string, ok bool) {
	if ok {
		fmt.Printf("ok   %s\n", name)
	} else {
		fmt.Printf("FAIL %s\n", name)
	}
}

func class(err error) string {
	switch {
	case err == nil:
		return "nil"
	case errors.Is(err, fs.ErrNotExist):
		return "notexist"
	case errors.Is(err, fs.ErrExist):
		return "exist"
	default:
		return "error"
	}
}

func main() {
	fmt.Println("args:", len(os.Args), strings.Join(os.Args[1:], ","))
	fmt.Println("environ:", len(os.Environ()))

	// --- mounts ---
	for _, d := range []string{"/pkg", "/in", "/out", "/ckpt", "/tmp", "/job", "/node"} {
		st, err := os.Stat(d)
		check("stat "+d, err == nil && st.IsDir())
	}
	_, err := os.Stat("/nonexistent")
	fmt.Println("stat /nonexistent:", class(err))

	// --- synthesized docs ---
	var spec struct {
		JobID  string            `json:"job_id"`
		Params map[string]string `json:"params"`
		Inputs []string          `json:"inputs"`
		Args   []string          `json:"args"`
	}
	b, err := os.ReadFile("/job/spec.json")
	check("read /job/spec.json", err == nil && json.Unmarshal(b, &spec) == nil)
	fmt.Println("spec params:", spec.Params, "inputs:", spec.Inputs)
	var node map[string]any
	b, err = os.ReadFile("/node/info.json")
	check("read /node/info.json", err == nil && json.Unmarshal(b, &node) == nil)
	_, hasGPU := node["gpu"]
	_, hasABI := node["abi_version"]
	fmt.Println("node has gpu key:", hasGPU, "abi_version key:", hasABI, "abi_version:", node["abi_version"])

	// --- /pkg ---
	pm, err := os.ReadFile("/pkg/manifest.json")
	check("read /pkg/manifest.json", err == nil && strings.Contains(string(pm), "wasitest"))
	ents, err := os.ReadDir("/pkg")
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	fmt.Println("/pkg entries:", names, class(err))

	// --- /in (read-only) ---
	var inFiles []string
	filepath.WalkDir("/in", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			st, _ := d.Info()
			inFiles = append(inFiles, fmt.Sprintf("%s:%d", p, st.Size()))
		}
		return nil
	})
	sort.Strings(inFiles)
	fmt.Println("/in files:", inFiles)
	if len(inFiles) > 0 {
		f, err := os.Open(strings.SplitN(inFiles[0], ":", 2)[0])
		check("open /in file", err == nil)
		buf := make([]byte, 16)
		n, _ := f.ReadAt(buf, 3)
		fmt.Printf("ReadAt(3) n=%d bytes=%x\n", n, buf[:n])
		pos, _ := f.Seek(-4, io.SeekEnd)
		n, _ = f.Read(buf)
		fmt.Printf("Seek(-4,end) pos-from-end ok=%v n=%d\n", pos >= 0, n)
		f.Close()
	}
	_, err = os.OpenFile("/in/new.txt", os.O_CREATE|os.O_WRONLY, 0o644)
	fmt.Println("create in /in fails:", err != nil)
	_, err = os.OpenFile("/pkg/manifest.json", os.O_WRONLY, 0o644)
	fmt.Println("write /pkg/manifest.json fails:", err != nil)
	fmt.Println("mkdir /in/x fails:", os.Mkdir("/in/x", 0o755) != nil)
	fmt.Println("remove /pkg/manifest.json fails:", os.Remove("/pkg/manifest.json") != nil)

	// --- /out: create, append, seek, truncate, rename, remove ---
	check("mkdir /out/sub/deep", os.MkdirAll("/out/sub/deep", 0o755) == nil)
	check("write /out/sub/a.txt", os.WriteFile("/out/sub/a.txt", []byte("hello"), 0o644) == nil)
	f, err := os.OpenFile("/out/sub/a.txt", os.O_APPEND|os.O_WRONLY, 0)
	check("open append", err == nil)
	f.WriteString(" world")
	f.Close()
	b, _ = os.ReadFile("/out/sub/a.txt")
	fmt.Printf("a.txt = %q\n", b)
	f, _ = os.OpenFile("/out/sub/a.txt", os.O_RDWR, 0)
	f.WriteAt([]byte("J"), 0)
	f.Seek(6, io.SeekStart)
	f.Write([]byte("W"))
	f.Truncate(9)
	st, _ := f.Stat()
	fmt.Println("size after truncate:", st.Size())
	f.Close()
	b, _ = os.ReadFile("/out/sub/a.txt")
	fmt.Printf("a.txt = %q\n", b)
	check("rename", os.Rename("/out/sub/a.txt", "/out/sub/deep/b.txt") == nil)
	_, err = os.Stat("/out/sub/a.txt")
	fmt.Println("old name:", class(err))
	check("write c.txt", os.WriteFile("/out/sub/c.txt", []byte("c"), 0o644) == nil)
	err = os.Remove("/out/sub")
	fmt.Println("remove non-empty dir fails:", err != nil)
	check("remove c.txt", os.Remove("/out/sub/c.txt") == nil)
	fmt.Println("remove again:", class(os.Remove("/out/sub/c.txt")))
	_, err = os.OpenFile("/out/sub/deep/b.txt", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	fmt.Println("O_EXCL on existing:", class(err))
	fmt.Println("mkdir existing:", class(os.Mkdir("/out/sub", 0o755)))
	var walked []string
	filepath.WalkDir("/out", func(p string, d fs.DirEntry, err error) error {
		kind := "f"
		if d.IsDir() {
			kind = "d"
		}
		walked = append(walked, kind+":"+p)
		return nil
	})
	fmt.Println("walk /out:", walked)

	// --- /tmp: a big file, sparse write, digest ---
	big := make([]byte, 3<<20+17)
	for i := range big {
		big[i] = byte(i*7 + i>>8)
	}
	check("write 3MiB", os.WriteFile("/tmp/big.bin", big, 0o644) == nil)
	rd, _ := os.ReadFile("/tmp/big.bin")
	h := sha256.Sum256(rd)
	fmt.Println("big sha256:", hex.EncodeToString(h[:8]), "len:", len(rd))
	f, _ = os.OpenFile("/tmp/sparse", os.O_CREATE|os.O_RDWR, 0o644)
	f.WriteAt([]byte{1}, 100000)
	st, _ = f.Stat()
	f.Close()
	rd, _ = os.ReadFile("/tmp/sparse")
	fmt.Println("sparse size:", st.Size(), "zeros:", rd[0] == 0 && rd[99999] == 0 && rd[100000] == 1)
	ents, _ = os.ReadDir("/tmp")
	for _, e := range ents {
		fmt.Println("/tmp has", e.Name())
	}
	fmt.Println("/ckpt empty:", func() bool { e, _ := os.ReadDir("/ckpt"); return len(e) == 0 }())
	check("write /ckpt/state", os.WriteFile("/ckpt/state", []byte("s"), 0o644) == nil)

	// --- time ---
	t0 := time.Now()
	time.Sleep(60 * time.Millisecond)
	d := time.Since(t0)
	check("sleep 60ms (>=55ms, <2s)", d >= 55*time.Millisecond && d < 2*time.Second)
	check("wall clock after 2020", time.Now().Year() >= 2024)

	// --- result file ---
	res, _ := json.Marshal(map[string]any{"ok": true, "big": hex.EncodeToString(h[:4])})
	check("write result", os.WriteFile("/out/result.json", res, 0o644) == nil)
	fmt.Fprintln(os.Stderr, "wasitest: stderr line")
	fmt.Println("wasitest: done")
}
