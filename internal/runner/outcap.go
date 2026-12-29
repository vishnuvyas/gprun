package runner

import (
	"bytes"
	"encoding/json"
	"io"
	"sync"

	"gpurun/internal/events"
)

// Limits for captured guest output.
const (
	maxOutputLine  = 8 << 10  // longer lines are split into chunks (partial: true)
	maxOutputBytes = 32 << 20 // total captured per run; the rest still reaches the terminal
)

// outputCapture records the guest's stdout/stderr (its CPU-side logging: println, eprintln!,
// panic messages, JSON lines from logging libraries) as guest_output events, line by line,
// while passing every byte through to the real writers unchanged.
type outputCapture struct {
	mu      sync.Mutex // guards budget/dropped; each tee also has its own lock
	remain  int64
	dropped int64
	stdout  *lineTee
	stderr  *lineTee
}

func newOutputCapture(rec *events.Recorder, stdout, stderr io.Writer) *outputCapture {
	c := &outputCapture{remain: maxOutputBytes}
	c.stdout = &lineTee{dst: stdout, rec: rec, stream: "stdout", cap: c}
	c.stderr = &lineTee{dst: stderr, rec: rec, stream: "stderr", cap: c}
	return c
}

// take reserves n bytes of the capture budget; false means the budget is spent.
func (c *outputCapture) take(n int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.remain < int64(n) {
		c.dropped += int64(n)
		return false
	}
	c.remain -= int64(n)
	return true
}

// Flush records any unterminated trailing lines. Nil-safe.
func (c *outputCapture) Flush() {
	if c == nil {
		return
	}
	c.stdout.flush()
	c.stderr.flush()
}

// Dropped is the number of output bytes not recorded because the budget ran out. Nil-safe.
func (c *outputCapture) Dropped() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dropped
}

// lineTee is an io.Writer that forwards to dst and records complete lines.
type lineTee struct {
	dst    io.Writer
	rec    *events.Recorder
	stream string
	cap    *outputCapture

	mu  sync.Mutex
	buf []byte
}

func (t *lineTee) Write(p []byte) (int, error) {
	n, err := t.dst.Write(p) // the terminal sees exactly what the guest wrote
	t.mu.Lock()
	t.capture(p[:n])
	t.mu.Unlock()
	return n, err
}

func (t *lineTee) capture(p []byte) {
	t.buf = append(t.buf, p...)
	for {
		i := bytes.IndexByte(t.buf, '\n')
		switch {
		case i >= 0 && i <= maxOutputLine:
			t.emit(t.buf[:i], false)
			t.buf = t.buf[i+1:]
		case len(t.buf) > maxOutputLine: // very long line (or no newline yet): emit a chunk
			t.emit(t.buf[:maxOutputLine], true)
			t.buf = t.buf[maxOutputLine:]
		default:
			if len(t.buf) == 0 {
				t.buf = nil // release the backing array
			}
			return
		}
	}
}

func (t *lineTee) flush() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.buf) > 0 {
		t.emit(t.buf, false)
		t.buf = nil
	}
}

func (t *lineTee) emit(line []byte, partial bool) {
	line = bytes.TrimSuffix(line, []byte{'\r'})
	if !t.cap.take(len(line) + 1) {
		return
	}
	f := map[string]any{"stream": t.stream, "line": string(line)}
	if partial {
		f["partial"] = true
	}
	// Logging libraries often print JSON lines (Go slog, Rust tracing-json, ...): keep them queryable.
	if len(line) > 1 && line[0] == '{' && json.Valid(line) {
		f["json"] = json.RawMessage(append([]byte(nil), line...))
	}
	t.rec.EmitBounded("guest_output", f)
}
