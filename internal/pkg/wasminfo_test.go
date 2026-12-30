package pkg

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// handWasm assembles: type () -> (), imports gpu.heartbeat and gpu.dispatch, one defined function,
// a memory (min 2, max 4 pages) and a code section whose single body is `code`.
func handWasm(code []byte) []byte {
	b := wasmWithImports(imp("gpu", "heartbeat", 0, 0), imp("gpu", "dispatch", 0, 0))
	b = append(b, 3, 2, 1, 0)          // function section: 1 function of type 0
	b = append(b, 5, 4, 1, 1, 2, 4)    // memory section: flags=1 (max) min=2 max=4
	body := append([]byte{0}, code...) // no locals
	sec := append([]byte{1, byte(len(body))}, body...)
	b = append(b, 10, byte(len(sec)))
	return append(b, sec...)
}

func TestSummarizeWasm(t *testing.T) {
	// i32.const x3, memory.copy, v128.const, drop, end
	code := []byte{0x41, 0, 0x41, 0, 0x41, 0, 0xFC, 0x0A, 0, 0, 0xFD, 0x0C}
	code = append(code, make([]byte, 16)...)
	code = append(code, 0x1A, 0x0B)
	info, err := SummarizeWasm(handWasm(code))
	if err != nil {
		t.Fatal(err)
	}
	if info.Funcs != 3 || info.ImportedFuncs != 2 {
		t.Errorf("funcs %d imported %d", info.Funcs, info.ImportedFuncs)
	}
	if len(info.GPUImports) != 2 || info.GPUImports[0] != "dispatch" || info.GPUImports[1] != "heartbeat" {
		t.Errorf("gpu imports %v", info.GPUImports)
	}
	if !info.HasMemory || info.MemoryMinPages != 2 || info.MemoryMaxPages != 4 {
		t.Errorf("memory %+v", info)
	}
	if !info.SIMD || !info.BulkMemory || info.Atomics || !info.CodeScanned {
		t.Errorf("flags simd=%v bulk=%v atomics=%v scanned=%v", info.SIMD, info.BulkMemory, info.Atomics, info.CodeScanned)
	}
	if info.CodeBytes == 0 {
		t.Error("code bytes not counted")
	}
}

// A 0xFD byte inside an i32.const immediate is not an instruction: no false SIMD.
func TestSummarizeWasmNoFalsePositive(t *testing.T) {
	// i32.const with the LEB bytes 0xFD 0x7F (continuation then end), drop, end
	info, err := SummarizeWasm(handWasm([]byte{0x41, 0xFD, 0x7F, 0x1A, 0x0B}))
	if err != nil {
		t.Fatal(err)
	}
	if info.SIMD || info.BulkMemory || !info.CodeScanned {
		t.Errorf("simd=%v bulk=%v scanned=%v", info.SIMD, info.BulkMemory, info.CodeScanned)
	}
}

func TestSummarizeWasmErrors(t *testing.T) {
	if _, err := SummarizeWasm([]byte("nope")); err == nil {
		t.Error("garbage accepted")
	}
	w := handWasm([]byte{0x0B})
	if _, err := SummarizeWasm(w[:len(w)-4]); err == nil {
		t.Error("truncated accepted")
	}
}

// The real thing: a Go wasip1 guest (hundreds of functions, bulk memory). Skipped when the Go
// toolchain cannot build it.
func TestSummarizeRealGoGuest(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	os.WriteFile(src, []byte("package main\n\n//go:wasmimport gpu heartbeat\nfunc heartbeat(step, total int64) uint32\n\nfunc main() { heartbeat(1, 2) }\n"), 0o644)
	out := filepath.Join(dir, "main.wasm")
	cmd := exec.Command("go", "build", "-o", out, src)
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "CGO_ENABLED=0", "GOFLAGS=-mod=mod")
	cmd.Dir = dir
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Skip("cannot build a wasip1 guest: ", err, string(b))
	}
	wasm, _ := os.ReadFile(out)
	info, err := SummarizeWasm(wasm)
	if err != nil {
		t.Fatal(err)
	}
	if info.Funcs < 100 || !info.CodeScanned || !info.HasMemory || info.CodeBytes < 10000 {
		t.Errorf("%+v", info)
	}
	if len(info.GPUImports) != 1 || info.GPUImports[0] != "heartbeat" {
		t.Errorf("gpu imports %v", info.GPUImports)
	}
}

func TestShaders(t *testing.T) {
	files := map[string][]byte{
		"shaders/a.wgsl": []byte("@compute @workgroup_size(64) fn main() {}\n"),
		"shaders/b.wgsl": []byte("@compute @workgroup_size(8, 8, 2)\nfn f() {}\n@workgroup_size( 16 , 4 ) fn g() {}"),
		"readme.txt":     []byte("@workgroup_size(1024)"),
	}
	p := &Package{FS: newMemFS(files)}
	for n := range files {
		p.Files = append(p.Files, n)
	}
	si := p.Shaders()
	if si.Count != 2 || si.MaxWorkgroupInvocations != 128 || si.Bytes == 0 {
		t.Errorf("%+v", si)
	}
}

func TestManifestEtaHint(t *testing.T) {
	m, err := ParseManifest([]byte(`{"name":"x","entry":"m.wasm","eta_hint":{"fixed_seconds":3,"seconds_per_input_mib":0.5}}`))
	if err != nil || m.EtaHint == nil || m.EtaHint.FixedSeconds != 3 || m.EtaHint.SecondsPerInputMiB != 0.5 {
		t.Fatalf("%+v %v", m, err)
	}
	if _, err := ParseManifest([]byte(`{"name":"x","entry":"m.wasm","eta_hint":{"fixed_seconds":-1}}`)); err == nil {
		t.Error("negative hint accepted")
	}
	m, _ = ParseManifest([]byte(`{"name":"x","entry":"m.wasm","eta_hint":{}}`))
	if m.EtaHint != nil {
		t.Error("empty hint should be dropped")
	}
}
