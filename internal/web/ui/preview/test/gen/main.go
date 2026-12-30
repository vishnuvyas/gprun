// gen: writes the deterministic test inputs and jobs.json for the preview test server.
//
//	go run ./internal/web/ui/preview/test/gen -out $TMPDIR/preview-test
//
// Packages (pkgs/<name>.tar) are built by setup.sh first; jobs whose tar is missing are skipped.
package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gpurun/internal/pkg"
)

type input struct {
	Path string `json:"path"`
	File string `json:"file"`
}

type job struct {
	Package string            `json:"package"`
	Inputs  []input           `json:"inputs,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Params  map[string]string `json:"params,omitempty"`
	Limits  map[string]any    `json:"limits,omitempty"`
	// Test-only behaviours of the fake server.
	BadSHA     bool     `json:"bad_sha,omitempty"`          // advertise a wrong package sha256
	FakeInputs int64    `json:"fake_input_bytes,omitempty"` // advertise one input of this size (served as zeros)
	Notes      []string `json:"notes,omitempty"`
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "gen:", err)
		os.Exit(1)
	}
}

func writeF32(path string, n int, f func(i int) float32) {
	must(os.MkdirAll(filepath.Dir(path), 0o755))
	b := make([]byte, 4*n)
	for i := 0; i < n; i++ {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(f(i)))
	}
	must(os.WriteFile(path, b, 0o644))
}

// corpus: pseudo-text with some structure so a tiny byte-level LM can learn a little.
func corpus(n int, seed int64) []byte {
	words := []string{"the", "quick", "brown", "fox", "jumps", "over", "lazy", "dog", "gpu", "kernel", "buffer", "shader", "wasm", "guest", "host", "queue", "job", "worker", "preview", "browser"}
	r := rand.New(rand.NewSource(seed))
	out := make([]byte, 0, n+16)
	for len(out) < n {
		out = append(out, words[r.Intn(len(words))]...)
		switch r.Intn(8) {
		case 0:
			out = append(out, ".\n"...)
		default:
			out = append(out, ' ')
		}
	}
	return out[:n]
}

func leb(n int) []byte {
	var out []byte
	for {
		b := byte(n & 0x7f)
		n >>= 7
		if n != 0 {
			out = append(out, b|0x80)
			continue
		}
		return append(out, b)
	}
}

func name(s string) []byte { return append(leb(len(s)), s...) }

func section(id byte, payload []byte) []byte {
	return append(append([]byte{id}, leb(len(payload))...), payload...)
}

// evilWasm builds a minimal guest that imports one forbidden thing (function module.name, or a memory when
// memory is true) and exports _start. The preview runtime must refuse to instantiate it.
func evilWasm(module, fn string, memory bool) []byte {
	var b bytes.Buffer
	b.Write([]byte{0, 'a', 's', 'm', 1, 0, 0, 0})
	b.Write(section(1, []byte{1, 0x60, 0, 0}))
	var imp bytes.Buffer
	imp.Write(leb(1))
	imp.Write(name(module))
	imp.Write(name(fn))
	if memory {
		imp.Write([]byte{2, 0, 1}) // memory, no max, min 1 page
	} else {
		imp.Write([]byte{0, 0}) // func, type 0
	}
	b.Write(section(2, imp.Bytes()))
	nimp := 0
	if !memory {
		nimp = 1
	}
	b.Write(section(3, []byte{1, 0}))
	b.Write(section(7, append(append([]byte{1}, name("_start")...), 0, byte(nimp))))
	b.Write(section(10, []byte{1, 2, 0, 0x0b}))
	return b.Bytes()
}

func evilPackage(dir, id string, wasm []byte) string {
	d := filepath.Join(dir, "build", id)
	must(os.MkdirAll(d, 0o755))
	must(os.WriteFile(filepath.Join(d, "main.wasm"), wasm, 0o644))
	must(os.WriteFile(filepath.Join(d, "manifest.json"), []byte(`{"name":"`+id+`","version":"0","entry":"main.wasm"}`), 0o644))
	rel := filepath.Join("pkgs", id+".tar")
	must(pkg.Pack(d, filepath.Join(dir, rel)))
	return rel
}

func main() {
	dir := flag.String("out", "", "output directory (same as setup.sh's OUT)")
	probes := flag.String("probes", "internal/web/ui/preview/test/shaderprobe", "WGSL probe directory (relative to the repository root)")
	flag.Parse()
	if *dir == "" {
		fmt.Fprintln(os.Stderr, "usage: gen -out DIR")
		os.Exit(2)
	}
	in := filepath.Join(*dir, "inputs")
	writeF32(filepath.Join(in, "vecscale", "vec.f32"), 1_000_000, func(i int) float32 { return float32(i%1000)*0.25 - 100 })
	must(os.MkdirAll(filepath.Join(in, "cpuhash"), 0o755))
	must(os.WriteFile(filepath.Join(in, "cpuhash", "a.bin"), corpus(300_000, 1), 0o644))
	must(os.WriteFile(filepath.Join(in, "cpuhash", "sub-b.bin"), corpus(70_000, 2), 0o644))
	must(os.MkdirAll(filepath.Join(in, "gpt"), 0o755))
	must(os.WriteFile(filepath.Join(in, "gpt", "train.u8"), corpus(4<<20, 3), 0o644))
	must(os.WriteFile(filepath.Join(in, "gpt", "val.u8"), corpus(1<<20, 4), 0o644))
	// a 200 MiB input (under the 256 MiB cap) for the large-input path
	big := filepath.Join(in, "big", "big.bin")
	if st, err := os.Stat(big); err != nil || st.Size() != 200<<20 {
		must(os.MkdirAll(filepath.Dir(big), 0o755))
		pat := corpus(1<<20, 9)
		f, err := os.Create(big)
		must(err)
		for i := 0; i < 200; i++ {
			pat[0] = byte(i) // make the megabytes differ
			_, err := f.Write(pat)
			must(err)
		}
		must(f.Close())
	}
	must(os.MkdirAll(filepath.Join(in, "wasitest"), 0o755))
	must(os.WriteFile(filepath.Join(in, "wasitest", "data.bin"), corpus(5000, 5), 0o644))
	must(os.MkdirAll(filepath.Join(in, "wasitest", "nested"), 0o755))
	must(os.WriteFile(filepath.Join(in, "wasitest", "nested", "x.txt"), []byte("nested input\n"), 0o644))

	vec := []input{{"vec.f32", "inputs/vecscale/vec.f32"}}
	gpt := []input{{"train.u8", "inputs/gpt/train.u8"}, {"val.u8", "inputs/gpt/val.u8"}}
	jobs := map[string]job{
		"vecscale":       {Package: "pkgs/vecscale.tar", Inputs: vec, Params: map[string]string{"factor": "3"}},
		"matmul":         {Package: "pkgs/matmul.tar", Args: []string{"-n", "512", "-iters", "5"}},
		"mlp":            {Package: "pkgs/mlp.tar"},
		"nbody":          {Package: "pkgs/nbody.tar", Args: []string{"-n", "2048", "-steps", "20"}},
		"cpuhash":        {Package: "pkgs/cpuhash.tar", Inputs: []input{{"a.bin", "inputs/cpuhash/a.bin"}, {"sub/b.bin", "inputs/cpuhash/sub-b.bin"}}, Params: map[string]string{"limit": "2000000"}},
		"cpuhash-200mib": {Package: "pkgs/cpuhash.tar", Inputs: []input{{"big.bin", "inputs/big/big.bin"}}, Params: map[string]string{"limit": "1000"}},
		"failure":        {Package: "pkgs/failure.tar", Args: []string{"shader"}},
		"failure-bind":   {Package: "pkgs/failure.tar", Args: []string{"bindings"}},
		"failure-read":   {Package: "pkgs/failure.tar", Args: []string{"read"}},
		"failure-ok":     {Package: "pkgs/failure.tar", Args: []string{"ok"}},
		"hang":           {Package: "pkgs/hang.tar"},
		"hang-busy":      {Package: "pkgs/hang.tar", Args: []string{"-busy"}},
		"spin":           {Package: "pkgs/spin.tar"},
		"spin-short":     {Package: "pkgs/spin.tar", Args: []string{"-seconds", "1.5"}},
		"spin-nohb":      {Package: "pkgs/spin.tar", Args: []string{"-seconds", "7", "-hb=false", "-iters", "4", "-work", "20000"}},
		"microbench":     {Package: "pkgs/microbench.tar"},
		"gpt-overhead":   {Package: "pkgs/gptbench.tar", Args: []string{"-mode", "overhead"}},
		"memhog":         {Package: "pkgs/memhog.tar"},
		"wasitest":       {Package: "pkgs/wasitest.tar", Params: map[string]string{"p1": "v1"}, Inputs: []input{{"data.bin", "inputs/wasitest/data.bin"}, {"nested/x.txt", "inputs/wasitest/nested/x.txt"}}, Args: []string{"extra"}},
		"ckptdemo":       {Package: "pkgs/ckptdemo.tar", Args: []string{"-steps", "40", "-every", "10", "-gpu"}},
		"rust":           {Package: "pkgs/rustguest.tar"},
		"gpt-check":      {Package: "pkgs/gptbench.tar", Args: []string{"-mode", "check"}},
		"gpt-tiny":       {Package: "pkgs/gptbench.tar", Inputs: gpt, Args: []string{"-tiny", "-steps", "20", "-log", "5", "-eval", "0,20"}},
		"gpt":            {Package: "pkgs/gptbench.tar", Inputs: gpt, Args: []string{"-steps", "30", "-log", "5", "-eval", "0"}},
		"badsha":         {Package: "pkgs/vecscale.tar", Inputs: vec, BadSHA: true},
		"bigin":          {Package: "pkgs/vecscale.tar", FakeInputs: 300 << 20},
	}
	// WGSL dialect probes: one job per file, run by the shadercheck guest.
	addProbe := func(name string, src []byte) {
		d := filepath.Join(in, "probes", name)
		must(os.MkdirAll(d, 0o755))
		must(os.WriteFile(filepath.Join(d, "probe.wgsl"), src, 0o644))
		jobs["probe-"+name] = job{Package: "pkgs/shadercheck.tar", Inputs: []input{{"probe.wgsl", "inputs/probes/" + name + "/probe.wgsl"}}}
	}
	if ents, err := os.ReadDir(*probes); err == nil {
		for _, e := range ents {
			if strings.HasSuffix(e.Name(), ".wgsl") {
				b, err := os.ReadFile(filepath.Join(*probes, e.Name()))
				must(err)
				addProbe(strings.TrimSuffix(e.Name(), ".wgsl"), b)
			}
		}
	}
	if b, err := os.ReadFile("bench/gpurun/shaders/attn_v1_unused.wgsl"); err == nil { // the unused first attention kernels of the GPT bench
		// the kernel file has __NAME__ placeholders the guest substitutes before compiling; use 16 for all
		src := regexp.MustCompile(`__[A-Z0-9_]+__`).ReplaceAll(b, []byte("16"))
		addProbe("bench-attn_v1_unused", append([]byte("// entries: attn_fwd,attn_dvec,attn_bwd_q,attn_bwd_kv\n"), src...))
	}
	jobs["evil-fetch"] = job{Package: evilPackage(*dir, "evil-fetch", evilWasm("env", "fetch", false))}
	jobs["evil-postmessage"] = job{Package: evilPackage(*dir, "evil-postmessage", evilWasm("worker", "postMessage", false))}
	jobs["evil-wasi-socket"] = job{Package: evilPackage(*dir, "evil-wasi-socket", evilWasm("wasi_snapshot_preview1", "sock_open", false))}
	jobs["evil-memory-import"] = job{Package: evilPackage(*dir, "evil-memory-import", evilWasm("env", "memory", true))}
	for id, j := range jobs {
		if _, err := os.Stat(filepath.Join(*dir, j.Package)); err != nil {
			fmt.Fprintf(os.Stderr, "gen: skipping job %q: %v\n", id, err)
			delete(jobs, id)
		}
	}
	b, _ := json.MarshalIndent(jobs, "", "  ")
	must(os.WriteFile(filepath.Join(*dir, "jobs.json"), b, 0o644))
	fmt.Printf("gen: %d jobs written to %s/jobs.json\n", len(jobs), *dir)
}
