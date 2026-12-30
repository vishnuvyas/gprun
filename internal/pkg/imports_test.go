package pkg

import "testing"

// A hand-assembled module: type section (1 type: () -> ()), import section, no code.
func wasmWithImports(imps ...[]byte) []byte {
	b := []byte("\x00asm\x01\x00\x00\x00")
	b = append(b, 1, 4, 1, 0x60, 0, 0) // type section: one func type
	body := []byte{byte(len(imps))}
	for _, i := range imps {
		body = append(body, i...)
	}
	b = append(b, 2, byte(len(body)))
	return append(b, body...)
}

func imp(mod, field string, desc ...byte) []byte {
	out := []byte{byte(len(mod))}
	out = append(out, mod...)
	out = append(out, byte(len(field)))
	out = append(out, field...)
	return append(out, desc...)
}

func TestImportsModule(t *testing.T) {
	wasi := imp("wasi_snapshot_preview1", "fd_write", 0, 0)
	mem := imp("env", "memory", 2, 0, 1)
	tbl := imp("env", "tbl", 1, 0x70, 1, 1, 2)
	glob := imp("env", "g", 3, 0x7f, 0)
	gpu := imp("gpu", "heartbeat", 0, 0)
	cases := []struct {
		name string
		wasm []byte
		want bool
	}{
		{"none", wasmWithImports(wasi), false},
		{"gpu last", wasmWithImports(wasi, mem, tbl, glob, gpu), true},
		{"gpu first", wasmWithImports(gpu, wasi), true},
		{"similar name", wasmWithImports(imp("gpux", "f", 0, 0), imp("gp", "f", 0, 0)), false},
		{"no import section", []byte("\x00asm\x01\x00\x00\x00\x01\x04\x01\x60\x00\x00"), false},
	}
	for _, c := range cases {
		got, err := ImportsModule(c.wasm, "gpu")
		if err != nil || got != c.want {
			t.Errorf("%s: got %v, %v want %v", c.name, got, err, c.want)
		}
	}
	if _, err := ImportsModule([]byte("nope"), "gpu"); err == nil {
		t.Error("garbage accepted")
	}
	w := wasmWithImports(wasi, gpu)
	if _, err := ImportsModule(w[:len(w)-3], "gpu"); err == nil {
		t.Error("truncated module accepted")
	}
}
