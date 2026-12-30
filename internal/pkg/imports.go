package pkg

import (
	"errors"
	"fmt"
)

// ImportsModule reports whether the wasm binary imports anything from the given module (for
// example "gpu"). It reads only the import section, so it is cheap and does not compile the
// module. A guest that imports the gpu module needs a GPU slot: `gpurun submit` sets
// requirements.gpu from it and a worker refuses (with a clear error) to run such a guest on a job
// that holds none.
func ImportsModule(wasm []byte, module string) (bool, error) {
	if len(wasm) < 8 || string(wasm[:4]) != "\x00asm" {
		return false, errors.New("not a wasm binary")
	}
	r := &wasmReader{b: wasm, p: 8}
	for r.p < len(r.b) {
		id := r.byte()
		size := r.u32()
		if r.err != nil {
			return false, r.err
		}
		end := r.p + int(size)
		if int(size) < 0 || end > len(r.b) || end < r.p {
			return false, errors.New("truncated wasm section")
		}
		if id != 2 { // not the import section
			r.p = end
			continue
		}
		n := r.u32()
		for i := uint32(0); i < n && r.err == nil; i++ {
			mod := r.name()
			r.name() // field
			switch kind := r.byte(); kind {
			case 0: // func: type index
				r.u32()
			case 1: // table: reftype + limits
				r.byte()
				r.limits()
			case 2: // memory
				r.limits()
			case 3: // global: valtype + mutability
				r.byte()
				r.byte()
			case 4: // tag: attribute + type index
				r.byte()
				r.u32()
			default:
				return false, fmt.Errorf("unknown wasm import kind %d", kind)
			}
			if r.err == nil && mod == module {
				return true, nil
			}
		}
		return false, r.err
	}
	return false, nil
}

type wasmReader struct {
	b   []byte
	p   int
	err error
}

func (r *wasmReader) byte() byte {
	if r.err != nil || r.p >= len(r.b) {
		r.err = errors.New("truncated wasm")
		return 0
	}
	c := r.b[r.p]
	r.p++
	return c
}

func (r *wasmReader) u32() uint32 {
	var v uint32
	for shift := uint(0); shift < 35; shift += 7 {
		c := r.byte()
		if r.err != nil {
			return 0
		}
		v |= uint32(c&0x7f) << shift
		if c&0x80 == 0 {
			return v
		}
	}
	r.err = errors.New("bad wasm integer")
	return 0
}

func (r *wasmReader) name() string {
	n := int(r.u32())
	if r.err != nil || n < 0 || r.p+n > len(r.b) {
		r.err = errors.New("truncated wasm name")
		return ""
	}
	s := string(r.b[r.p : r.p+n])
	r.p += n
	return s
}

func (r *wasmReader) limits() {
	flag := r.byte()
	r.u32() // min
	if flag&1 != 0 {
		r.u32() // max
	}
}

// ImportNames lists the names of the functions the wasm binary imports from the given module
// (import section only, no compile). `gpurun submit` uses it to tell a guest that only needs the
// gpu module for heartbeat/log/checkpointing from one that uses the GPU.
func ImportNames(wasm []byte, module string) ([]string, error) {
	if len(wasm) < 8 || string(wasm[:4]) != "\x00asm" {
		return nil, errors.New("not a wasm binary")
	}
	r := &wasmReader{b: wasm, p: 8}
	var names []string
	for r.p < len(r.b) {
		id := r.byte()
		size := r.u32()
		if r.err != nil {
			return nil, r.err
		}
		end := r.p + int(size)
		if int(size) < 0 || end > len(r.b) || end < r.p {
			return nil, errors.New("truncated wasm section")
		}
		if id != 2 {
			r.p = end
			continue
		}
		n := r.u32()
		for i := uint32(0); i < n && r.err == nil; i++ {
			mod := r.name()
			field := r.name()
			switch kind := r.byte(); kind {
			case 0:
				r.u32()
				if mod == module {
					names = append(names, field)
				}
			case 1:
				r.byte()
				r.limits()
			case 2:
				r.limits()
			case 3:
				r.byte()
				r.byte()
			case 4:
				r.byte()
				r.u32()
			default:
				return nil, fmt.Errorf("unknown wasm import kind %d", kind)
			}
		}
		return names, r.err
	}
	return names, nil
}
