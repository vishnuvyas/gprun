// Package events records run telemetry as JSON lines in a gzip file, encoded with the
// standard library's log/slog JSONHandler. Files are grouped into weekly ISO-week
// directories (2026-W53/...) and old weeks are pruned (rotation; the standard library has none).
//
// Each line is one JSON object with the core keys ts (RFC3339Nano UTC), type, seq and run,
// plus event-specific keys. The gzip stream is sync-flushed at least once a second and on
// demand, so a run that hangs or is killed still leaves a file that `zcat` (or Read) can
// read up to the last flush; only the trailing unflushed bytes are lost.
package events

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Default limits.
const (
	DefaultMaxBounded = 200_000 // bounded events (guest logs/heartbeats) per run
	flushEvery        = time.Second
	Ext               = ".jsonl.gz"
	// DefaultKeepWeeks is how many ISO weeks of logs (including the current one) Prune keeps.
	DefaultKeepWeeks = 12
)

// DefaultDir returns the default log directory, ~/.gpurun/logs.
func DefaultDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".gpurun", "logs"), nil
}

// Recorder writes events. It is safe for concurrent use.
type Recorder struct {
	mu         sync.Mutex
	f          *os.File
	gz         *gzip.Writer
	h          slog.Handler
	sink       func(line []byte) // optional live tap, called under mu with each encoded line
	sentinel   string            // message slog is given; ReplaceAttr drops it (see newHandler)
	path       string
	runID      string
	seq        uint64
	bounded    int
	maxBounded int
	dropped    uint64
	lastFlush  time.Time
	closed     bool
}

// WeekDir is the rotation bucket for t: the UTC ISO week, e.g. "2026-W53".
func WeekDir(t time.Time) string {
	y, w := t.UTC().ISOWeek()
	return fmt.Sprintf("%04d-W%02d", y, w)
}

// Open creates <dir>/<ISO week>/<name>-<UTC timestamp>-<runid>.jsonl.gz (directories 0700,
// file 0600: logs may contain guest-supplied data). A run keeps its file for its whole life, so
// a run that crosses a week boundary stays in the week it started.
func Open(dir, name string) (*Recorder, error) { return OpenAt(dir, name, time.Now()) }

// OpenAt is Open with an explicit clock (tests).
func OpenAt(dir, name string, now time.Time) (*Recorder, error) {
	weekDir := filepath.Join(dir, WeekDir(now))
	if err := os.MkdirAll(weekDir, 0o700); err != nil {
		return nil, err
	}
	var rb [4]byte
	if _, err := rand.Read(rb[:]); err != nil {
		return nil, err
	}
	runID := hex.EncodeToString(rb[:])
	file := fmt.Sprintf("%s-%s-%s%s", sanitize(name), now.UTC().Format("20060102T150405Z"), runID, Ext)
	path := filepath.Join(weekDir, file)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	gz := gzip.NewWriter(f)
	sentinel := "gpurun-builtin-msg-" + runID + hex.EncodeToString(rb[:])
	r := &Recorder{
		f: f, gz: gz, sentinel: sentinel, path: path, runID: runID,
		maxBounded: DefaultMaxBounded, lastFlush: time.Now(),
	}
	r.h = newHandler(sinkWriter{r}, sentinel)
	return r, nil
}

// sinkWriter is the destination of the slog handler: the gzip stream, plus the optional live
// sink. slog issues exactly one Write per record (one JSON line ending in '\n'), always from
// Recorder.write, i.e. with r.mu held.
type sinkWriter struct{ r *Recorder }

func (w sinkWriter) Write(p []byte) (int, error) {
	n, err := w.r.gz.Write(p)
	if w.r.sink != nil {
		w.r.sink(p)
	}
	return n, err
}

// SetSink installs a live tap: fn receives every event line as it is written (the JSON
// object followed by '\n'; the slice is only valid during the call, so copy it to keep it).
// fn runs with the recorder locked: it must be fast, must not block, and must not call
// back into the Recorder. Events dropped by the bounded-event cap are not delivered.
// Pass nil to remove the tap. Nil-safe.
func (r *Recorder) SetSink(fn func(line []byte)) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.sink = fn
	r.mu.Unlock()
}

// newHandler builds the slog JSON encoder. Events are emitted as slog records with a zero
// time (so slog adds no "time") and a sentinel message; ReplaceAttr drops slog's built-in
// level and message so the only keys are ours: ts, type, seq, run and the event's fields.
// A guest-supplied field that happens to be named "level" or "msg" is a normal attribute and
// is kept: built-ins are recognised by value (a slog.Level; the random sentinel string).
func newHandler(w io.Writer, sentinel string) slog.Handler {
	return slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level: slog.LevelDebug,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) > 0 {
				return a
			}
			switch a.Key {
			case slog.LevelKey:
				if _, ok := a.Value.Any().(slog.Level); ok && a.Value.Kind() == slog.KindAny {
					return slog.Attr{}
				}
			case slog.MessageKey:
				if a.Value.Kind() == slog.KindString && a.Value.String() == sentinel {
					return slog.Attr{}
				}
			}
			return a
		},
	})
}

func sanitize(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "run"
	}
	return b.String()
}

// Path is the log file path. RunID is the id stamped on every event.
func (r *Recorder) Path() string  { return r.path }
func (r *Recorder) RunID() string { return r.runID }

// SetMaxBounded changes the cap on bounded events (tests).
func (r *Recorder) SetMaxBounded(n int) {
	r.mu.Lock()
	r.maxBounded = n
	r.mu.Unlock()
}

// Dropped is the number of bounded events discarded because of the cap.
func (r *Recorder) Dropped() uint64 {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dropped
}

// Emit always writes the event (use for lifecycle, heartbeat and error events).
// A nil Recorder is a no-op, so callers need not check.
func (r *Recorder) Emit(typ string, fields map[string]any) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.write(typ, fields)
}

// EmitBounded writes the event unless the per-run cap on bounded events is reached, in
// which case it is counted in Dropped and false is returned. Use for guest-controlled volume.
func (r *Recorder) EmitBounded(typ string, fields map[string]any) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.bounded >= r.maxBounded {
		r.dropped++
		return false
	}
	r.bounded++
	r.write(typ, fields)
	return true
}

func (r *Recorder) write(typ string, fields map[string]any) {
	if r.closed {
		return
	}
	r.seq++
	attrs := make([]slog.Attr, 0, len(fields)+4)
	attrs = append(attrs,
		slog.String("ts", time.Now().UTC().Format(time.RFC3339Nano)),
		slog.String("type", typ),
		slog.Uint64("seq", r.seq),
		slog.String("run", r.runID),
	)
	keys := make([]string, 0, len(fields))
	for k := range fields {
		switch k {
		case "ts", "type", "seq", "run": // core keys are not overridable
		default:
			keys = append(keys, k)
		}
	}
	sort.Strings(keys) // stable key order
	for _, k := range keys {
		attrs = append(attrs, slog.Any(k, fields[k]))
	}
	rec := slog.NewRecord(time.Time{}, slog.LevelInfo, r.sentinel, 0) // zero time: slog emits no "time"
	rec.AddAttrs(attrs...)
	_ = r.h.Handle(context.Background(), rec) // one line per record, one Write to the gzip stream
	if time.Since(r.lastFlush) >= flushEvery {
		r.flush()
	}
}

func (r *Recorder) flush() {
	_ = r.gz.Flush() // sync flush: everything written so far is decodable
	r.lastFlush = time.Now()
}

// Flush makes everything written so far readable on disk.
func (r *Recorder) Flush() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed {
		r.flush()
	}
}

// Close finishes the gzip stream and closes the file.
func (r *Recorder) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	err := r.gz.Close()
	if e := r.f.Sync(); err == nil {
		err = e
	}
	if e := r.f.Close(); err == nil {
		err = e
	}
	return err
}

// ErrTruncated is returned (after delivering every readable line) by Read when the file
// ends mid-stream, i.e. the run did not close its log cleanly.
var ErrTruncated = errors.New("log file is truncated (the run did not finish cleanly)")

// Read streams the lines of a log file to fn, stopping early if fn returns false.
func Read(path string, fn func(line []byte) bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	br := bufio.NewReaderSize(gz, 1<<20)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 && line[len(line)-1] == '\n' {
			if !fn(line[:len(line)-1]) {
				return nil
			}
		}
		if err == io.EOF {
			return nil
		}
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return ErrTruncated
		}
		if err != nil {
			return err
		}
	}
}

// File describes a log file in a directory.
type File struct {
	Path    string
	Size    int64
	ModTime time.Time
}

var weekRE = regexp.MustCompile(`^(\d{4})-W(\d{2})$`)

// List returns the log files under dir (weekly directories, plus any loose files in dir
// itself), newest first.
func List(dir string) ([]File, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []File
	add := func(base string, es []os.DirEntry) {
		for _, e := range es {
			if e.IsDir() || !strings.HasSuffix(e.Name(), Ext) {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			out = append(out, File{Path: filepath.Join(base, e.Name()), Size: info.Size(), ModTime: info.ModTime()})
		}
	}
	add(dir, ents)
	for _, e := range ents {
		if e.IsDir() && weekRE.MatchString(e.Name()) {
			sub := filepath.Join(dir, e.Name())
			if es, err := os.ReadDir(sub); err == nil {
				add(sub, es)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ModTime.After(out[j].ModTime) })
	return out, nil
}

// weekStart is Monday 00:00 UTC of the given ISO week.
func weekStart(year, week int) time.Time {
	jan4 := time.Date(year, time.January, 4, 0, 0, 0, 0, time.UTC) // always in ISO week 1
	monday := jan4.AddDate(0, 0, -((int(jan4.Weekday()) + 6) % 7))
	return monday.AddDate(0, 0, (week-1)*7)
}

// Prune is the rotation step: it deletes the log files of weekly directories that fall outside
// the newest keepWeeks ISO weeks (counting the week containing now), then removes the emptied
// directories. keepWeeks <= 0 keeps everything. Only "YYYY-Www" directories are considered and
// only *.jsonl.gz files in them are removed, so nothing else under dir is ever touched, and
// the current week is never pruned. It returns the number of files removed.
func Prune(dir string, keepWeeks int, now time.Time) (int, error) {
	if keepWeeks <= 0 {
		return 0, nil
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	y, w := now.UTC().ISOWeek()
	cutoff := weekStart(y, w).AddDate(0, 0, -7*(keepWeeks-1)) // oldest week kept
	removed := 0
	var firstErr error
	for _, e := range ents {
		m := weekRE.FindStringSubmatch(e.Name())
		if !e.IsDir() || m == nil {
			continue
		}
		wy, _ := strconv.Atoi(m[1])
		ww, _ := strconv.Atoi(m[2])
		if ww < 1 || ww > 53 || !weekStart(wy, ww).Before(cutoff) {
			continue
		}
		sub := filepath.Join(dir, e.Name())
		files, err := os.ReadDir(sub)
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), Ext) {
				continue
			}
			if err := os.Remove(filepath.Join(sub, f.Name())); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			removed++
		}
		os.Remove(sub) // only succeeds if now empty
	}
	return removed, firstErr
}
