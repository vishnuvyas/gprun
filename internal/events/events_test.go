package events

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func readAll(t *testing.T, path string) ([]map[string]any, error) {
	t.Helper()
	var out []map[string]any
	err := Read(path, func(line []byte) bool {
		var m map[string]any
		if err := json.Unmarshal(line, &m); err != nil {
			t.Fatalf("bad JSON line %q: %v", line, err)
		}
		out = append(out, m)
		return true
	})
	return out, err
}

func TestRoundTripAndCoreKeys(t *testing.T) {
	r, err := Open(t.TempDir(), "my pkg/1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(r.Path(), Ext) || strings.ContainsAny(filepath.Base(r.Path()), " /") {
		t.Errorf("unsafe file name %q", r.Path())
	}
	r.Emit("a", map[string]any{"x": 1, "type": "spoofed", "seq": 99})
	r.EmitBounded("b", map[string]any{"raw": json.RawMessage(`{"k":[1,2]}`)})
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	ev, err := readAll(t, r.Path())
	if err != nil {
		t.Fatal(err)
	}
	if len(ev) != 2 {
		t.Fatalf("got %d events", len(ev))
	}
	if ev[0]["type"] != "a" || ev[0]["seq"].(float64) != 1 || ev[0]["run"] != r.RunID() || ev[0]["x"].(float64) != 1 {
		t.Errorf("core keys must not be overridable by fields: %v", ev[0])
	}
	if _, ok := ev[0]["ts"].(string); !ok {
		t.Errorf("missing ts: %v", ev[0])
	}
	if ev[1]["seq"].(float64) != 2 || ev[1]["raw"].(map[string]any)["k"] == nil {
		t.Errorf("event 2: %v", ev[1])
	}
	st, _ := os.Stat(r.Path())
	if st.Mode().Perm() != 0o600 {
		t.Errorf("file mode %v, want 0600", st.Mode().Perm())
	}
}

// A run that hangs or is killed never calls Close. Flushed events must still be readable.
func TestFlushedEventsSurviveWithoutClose(t *testing.T) {
	r, err := Open(t.TempDir(), "crash")
	if err != nil {
		t.Fatal(err)
	}
	r.Emit("one", nil)
	r.Emit("two", nil)
	r.Flush()
	r.Emit("unflushed", nil) // may be lost: no flush after this one

	ev, err := readAll(t, r.Path())
	if !errors.Is(err, ErrTruncated) {
		t.Fatalf("err = %v, want ErrTruncated", err)
	}
	if len(ev) < 2 || ev[0]["type"] != "one" || ev[1]["type"] != "two" {
		t.Fatalf("flushed events lost: %v", ev)
	}
	r.Close()
}

func TestBoundedCap(t *testing.T) {
	r, err := Open(t.TempDir(), "cap")
	if err != nil {
		t.Fatal(err)
	}
	r.SetMaxBounded(3)
	for i := 0; i < 10; i++ {
		r.EmitBounded("log", map[string]any{"i": i})
	}
	r.Emit("run_end", nil) // unbounded events are never dropped
	r.Close()
	if r.Dropped() != 7 {
		t.Errorf("dropped = %d, want 7", r.Dropped())
	}
	ev, err := readAll(t, r.Path())
	if err != nil || len(ev) != 4 || ev[3]["type"] != "run_end" {
		t.Fatalf("events=%d err=%v", len(ev), err)
	}
}

func TestNilRecorderIsNoop(t *testing.T) {
	var r *Recorder
	r.Emit("x", nil)
	r.EmitBounded("x", nil)
	r.Flush()
	if r.Dropped() != 0 || r.Close() != nil {
		t.Fatal("nil recorder must be inert")
	}
}

func TestListNewestFirst(t *testing.T) {
	dir := t.TempDir()
	a, _ := Open(dir, "a")
	a.Close()
	os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("x"), 0o600)
	files, err := List(dir)
	if err != nil || len(files) != 1 || files[0].Path != a.Path() {
		t.Fatalf("files=%v err=%v", files, err)
	}
}

// Guest-supplied fields named like slog's built-ins ("level", "msg", "time") must survive as
// ordinary keys, keys must not be duplicated, and our core keys must win over fields.
func TestSlogEncodingKeepsSchema(t *testing.T) {
	r, err := Open(t.TempDir(), "schema")
	if err != nil {
		t.Fatal(err)
	}
	r.Emit("guest_log", map[string]any{"level": "warn", "msg": "hello", "time": "noon", "source": "x", "type": "spoof", "n": 1})
	r.Close()

	var raw string
	Read(r.Path(), func(line []byte) bool { raw = string(line); return true })

	// strict decode: every key exactly once
	dec := json.NewDecoder(strings.NewReader(raw))
	if _, err := dec.Token(); err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for dec.More() {
		k, _ := dec.Token()
		seen[k.(string)]++
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			t.Fatal(err)
		}
	}
	for k, n := range seen {
		if n != 1 {
			t.Errorf("key %q appears %d times in %s", k, n, raw)
		}
	}
	var m map[string]any
	json.Unmarshal([]byte(raw), &m)
	if m["type"] != "guest_log" || m["level"] != "warn" || m["msg"] != "hello" || m["time"] != "noon" || m["source"] != "x" {
		t.Errorf("fields mangled: %s", raw)
	}
	for _, k := range []string{"ts", "seq", "run"} {
		if _, ok := m[k]; !ok {
			t.Errorf("missing core key %q in %s", k, raw)
		}
	}
	// slog's own built-ins must not leak in beyond ours: exactly these keys.
	if len(seen) != 9 { // ts type seq run level msg time source n
		t.Errorf("unexpected keys: %v", seen)
	}
}

func TestWeekDirISOBoundaries(t *testing.T) {
	cases := []struct {
		t    time.Time
		want string
	}{
		{time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC), "2026-W53"},
		{time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), "2026-W53"}, // Fri Jan 1 2027 is still ISO 2026-W53
		{time.Date(2027, 1, 3, 23, 59, 59, 0, time.UTC), "2026-W53"},
		{time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC), "2027-W01"}, // Monday
		{time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), "2026-W01"},
	}
	for _, c := range cases {
		if got := WeekDir(c.t); got != c.want {
			t.Errorf("WeekDir(%v) = %s, want %s", c.t, got, c.want)
		}
	}
	// a time zone must not move a run to another week: UTC decides
	loc := time.FixedZone("x", -8*3600)
	if got := WeekDir(time.Date(2027, 1, 3, 20, 0, 0, 0, loc)); got != "2027-W01" { // = Jan 4 04:00 UTC
		t.Errorf("zone handling: %s", got)
	}
}

func TestOpenAtUsesWeeklyDirectory(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC)
	r, err := OpenAt(dir, "job", now)
	if err != nil {
		t.Fatal(err)
	}
	r.Emit("x", nil)
	r.Close()
	if want := filepath.Join(dir, "2027-W01"); filepath.Dir(r.Path()) != want {
		t.Fatalf("file in %s, want %s", filepath.Dir(r.Path()), want)
	}
	st, _ := os.Stat(filepath.Dir(r.Path()))
	if st.Mode().Perm() != 0o700 {
		t.Errorf("week dir mode %v, want 0700", st.Mode().Perm())
	}
	files, _ := List(dir)
	if len(files) != 1 || files[0].Path != r.Path() {
		t.Errorf("List must find files in weekly dirs: %v", files)
	}
}

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPruneKeepsRecentWeeksOnly(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC) // 2027-W01
	// weeks, newest to oldest: 2027-W01, 2026-W53, 2026-W52, 2026-W51, 2026-W50
	for _, w := range []string{"2027-W01", "2026-W53", "2026-W52", "2026-W51", "2026-W50"} {
		touch(t, filepath.Join(dir, w, "a"+Ext))
		touch(t, filepath.Join(dir, w, "b"+Ext))
	}
	touch(t, filepath.Join(dir, "2026-W50", "notes.txt")) // not a log: must survive
	touch(t, filepath.Join(dir, "random-dir", "a"+Ext))   // not a week dir: untouched
	touch(t, filepath.Join(dir, "loose"+Ext))             // loose file at top level: untouched
	touch(t, filepath.Join(dir, "2026-W99", "a"+Ext))     // impossible week: untouched

	n, err := Prune(dir, 3, now) // keep 2027-W01, 2026-W53, 2026-W52
	if err != nil {
		t.Fatal(err)
	}
	if n != 4 {
		t.Errorf("removed %d files, want 4 (two each from W51 and W50)", n)
	}
	exists := func(p string) bool { _, err := os.Stat(filepath.Join(dir, p)); return err == nil }
	for _, p := range []string{"2027-W01/a" + Ext, "2026-W53/b" + Ext, "2026-W52/a" + Ext, "2026-W50/notes.txt", "random-dir/a" + Ext, "loose" + Ext, "2026-W99/a" + Ext} {
		if !exists(p) {
			t.Errorf("%s must survive pruning", p)
		}
	}
	for _, p := range []string{"2026-W51/a" + Ext, "2026-W51", "2026-W50/a" + Ext} {
		if exists(p) {
			t.Errorf("%s should have been pruned", p)
		}
	}
	if !exists("2026-W50") { // still holds notes.txt, so the directory stays
		t.Error("a week dir holding other files must not be removed")
	}
}

func TestPruneNeverTouchesCurrentWeekAndZeroKeepsAll(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC)
	touch(t, filepath.Join(dir, "2027-W01", "a"+Ext))
	touch(t, filepath.Join(dir, "2020-W10", "a"+Ext))
	if n, _ := Prune(dir, 1, now); n != 1 { // keep only the current week
		t.Errorf("removed %d, want 1", n)
	}
	if _, err := os.Stat(filepath.Join(dir, "2027-W01", "a"+Ext)); err != nil {
		t.Error("current week was pruned")
	}
	touch(t, filepath.Join(dir, "2020-W10", "a"+Ext))
	if n, _ := Prune(dir, 0, now); n != 0 {
		t.Errorf("keepWeeks=0 must keep everything, removed %d", n)
	}
	if n, err := Prune(filepath.Join(dir, "missing"), 3, now); n != 0 || err != nil {
		t.Errorf("missing dir: %d %v", n, err)
	}
}

func TestWeekStart(t *testing.T) {
	for _, c := range []struct {
		y, w int
		want string
	}{{2027, 1, "2027-01-04"}, {2026, 53, "2026-12-28"}, {2026, 1, "2025-12-29"}} {
		if got := weekStart(c.y, c.w).Format("2006-01-02"); got != c.want {
			t.Errorf("weekStart(%d,%d) = %s, want %s", c.y, c.w, got, c.want)
		}
	}
}

func TestSinkReceivesEveryWrittenLine(t *testing.T) {
	r, err := Open(t.TempDir(), "sink")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	r.SetSink(func(line []byte) { got = append(got, string(line)) }) // string() copies
	r.Emit("a", map[string]any{"n": 1})
	r.SetMaxBounded(0)
	r.EmitBounded("dropped", nil) // over the cap: neither written nor delivered
	r.Emit("b", nil)
	r.SetSink(nil)
	r.Emit("c", nil)
	r.Close()

	if len(got) != 2 || !strings.HasSuffix(got[0], "\n") || !strings.Contains(got[0], `"type":"a"`) || !strings.Contains(got[1], `"type":"b"`) {
		t.Fatalf("sink got %q", got)
	}
	var nilRec *Recorder
	nilRec.SetSink(func([]byte) {}) // must not panic
}
