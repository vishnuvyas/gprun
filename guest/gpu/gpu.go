// Package gpu is the guest-side wrapper around the gpurun "gpu" wasm imports.
package gpu

import (
	"errors"
	"fmt"
	"os"
	"unsafe"
)

// Buffer usage flags.
const (
	UsageStorage uint32 = 0
	UsageUniform uint32 = 1
)

// Errno values returned by the host.
var errnoNames = map[uint32]string{1: "invalid handle", 2: "out of range", 3: "validation/compile error", 4: "device error", 5: "other error",
	6: "checkpointing not enabled", 7: "checkpoint too large", 8: "checkpoint I/O error"}

// Error is a host error including the host's last_error text.
type Error struct {
	Op    string
	Errno uint32
	Msg   string
}

func (e *Error) Error() string {
	return fmt.Sprintf("gpu %s: %s (errno %d): %s", e.Op, errnoNames[e.Errno], e.Errno, e.Msg)
}

func lastErrorText() string {
	buf := make([]byte, 4096)
	n := lastError(unsafe.Pointer(&buf[0]), uint32(len(buf)))
	if n > uint32(len(buf)) {
		n = uint32(len(buf))
	}
	return string(buf[:n])
}

func errFor(op string, errno uint32) error {
	if errno == 0 {
		return nil
	}
	return &Error{Op: op, Errno: errno, Msg: lastErrorText()}
}

func zeroHandleErr(op string) error {
	return &Error{Op: op, Errno: 5, Msg: lastErrorText()}
}

func ptrOf(b []byte) unsafe.Pointer {
	if len(b) == 0 {
		return nil
	}
	return unsafe.Pointer(&b[0])
}

// Buffer is a GPU buffer.
type Buffer struct {
	h    uint32
	size uint64
}

// NewBuffer creates a buffer of size bytes.
func NewBuffer(size uint64, usage uint32) (*Buffer, error) {
	h := bufferCreate(size, usage)
	if h == 0 {
		return nil, zeroHandleErr("buffer_create")
	}
	return &Buffer{h: h, size: size}, nil
}

// Size returns the requested size in bytes.
func (b *Buffer) Size() uint64 { return b.size }

// Write uploads data at byte offset 0.
func (b *Buffer) Write(data []byte) error { return b.WriteAt(0, data) }

// WriteAt uploads data at the given byte offset.
func (b *Buffer) WriteAt(off uint64, data []byte) error {
	return errFor("buffer_write", bufferWrite(b.h, off, ptrOf(data), uint32(len(data))))
}

// Read downloads len(dst) bytes from offset 0 (blocks).
func (b *Buffer) Read(dst []byte) error { return b.ReadAt(0, dst) }

// ReadAt downloads len(dst) bytes from the given byte offset (blocks).
func (b *Buffer) ReadAt(off uint64, dst []byte) error {
	return errFor("buffer_read", bufferRead(b.h, off, ptrOf(dst), uint32(len(dst))))
}

// Destroy releases the buffer.
func (b *Buffer) Destroy() error { return errFor("buffer_destroy", bufferDestroy(b.h)) }

// Number is the set of 4-byte element types supported by the typed helpers.
type Number interface{ ~float32 | ~int32 | ~uint32 }

// Bytes reinterprets a slice as bytes without copying.
func Bytes[T Number](s []T) []byte {
	if len(s) == 0 {
		return nil
	}
	return unsafe.Slice((*byte)(unsafe.Pointer(&s[0])), len(s)*4)
}

// NewBufferFrom creates a buffer sized for s and uploads it.
func NewBufferFrom[T Number](s []T, usage uint32) (*Buffer, error) {
	b, err := NewBuffer(uint64(len(s))*4, usage)
	if err != nil {
		return nil, err
	}
	if err := b.Write(Bytes(s)); err != nil {
		return nil, err
	}
	return b, nil
}

// NewBufferN creates an uninitialised storage buffer for n 4-byte elements.
func NewBufferN(n int) (*Buffer, error) { return NewBuffer(uint64(n)*4, UsageStorage) }

// WriteSlice uploads a typed slice at offset 0.
func WriteSlice[T Number](b *Buffer, s []T) error { return b.Write(Bytes(s)) }

// ReadSlice downloads n elements of type T.
func ReadSlice[T Number](b *Buffer, n int) ([]T, error) {
	out := make([]T, n)
	return out, b.Read(Bytes(out))
}

// Shader is a compiled WGSL module.
type Shader struct{ h uint32 }

// NewShader compiles WGSL source.
func NewShader(src string) (*Shader, error) {
	b := []byte(src)
	h := shaderCreate(ptrOf(b), uint32(len(b)))
	if h == 0 {
		return nil, zeroHandleErr("shader_create")
	}
	return &Shader{h: h}, nil
}

// LoadShader reads a shader from /pkg/shaders/<name> and compiles it. Use
// replace pairs (old, new, old, new...) to substitute text, e.g. "__N__", "1024".
func LoadShader(name string, replace ...string) (*Shader, error) {
	src, err := ShaderSource(name, replace...)
	if err != nil {
		return nil, err
	}
	s, err := NewShader(src)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return s, nil
}

// ShaderSource reads /pkg/shaders/<name> and applies replacements.
func ShaderSource(name string, replace ...string) (string, error) {
	if len(replace)%2 != 0 {
		return "", errors.New("replace must be pairs")
	}
	raw, err := os.ReadFile("/pkg/shaders/" + name)
	if err != nil {
		return "", err
	}
	src := string(raw)
	for i := 0; i < len(replace); i += 2 {
		src = replaceAll(src, replace[i], replace[i+1])
	}
	return src, nil
}

func replaceAll(s, old, new string) string {
	var out []byte
	for {
		i := indexOf(s, old)
		if i < 0 {
			break
		}
		out = append(out, s[:i]...)
		out = append(out, new...)
		s = s[i+len(old):]
	}
	return string(append(out, s...))
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// Pipeline is a compute pipeline.
type Pipeline struct{ h uint32 }

// NewPipeline creates a compute pipeline for the named entry point.
func NewPipeline(s *Shader, entry string) (*Pipeline, error) {
	e := []byte(entry)
	h := pipelineCreate(s.h, ptrOf(e), uint32(len(e)))
	if h == 0 {
		return nil, zeroHandleErr("pipeline_create(" + entry + ")")
	}
	return &Pipeline{h: h}, nil
}

// Bind binds a buffer to @group(0) @binding(Slot).
type Bind struct {
	Slot   uint32
	Buffer *Buffer
}

type bindRaw struct{ slot, buf uint32 }

// Dispatch records a compute dispatch (does not wait).
func Dispatch(p *Pipeline, binds []Bind, x, y, z uint32) error {
	raw := make([]bindRaw, len(binds))
	for i, b := range binds {
		raw[i] = bindRaw{b.Slot, b.Buffer.h}
	}
	var ptr unsafe.Pointer
	if len(raw) > 0 {
		ptr = unsafe.Pointer(&raw[0])
	}
	return errFor("dispatch", dispatch(p.h, ptr, uint32(len(raw)), x, y, z))
}

// Binds is shorthand: Binds(a, b, c) binds slots 0,1,2.
func Binds(bufs ...*Buffer) []Bind {
	out := make([]Bind, len(bufs))
	for i, b := range bufs {
		out[i] = Bind{uint32(i), b}
	}
	return out
}

// Sync submits pending work and waits for the GPU to go idle.
func Sync() error { return errFor("sync", syncGPU()) }
