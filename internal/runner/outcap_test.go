package runner

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"gpurun/internal/events"
	"gpurun/internal/gpu"
)

func capture(t *testing.T, fn func(out, errw *lineTee)) (outBuf, errBuf string, ev []map[string]any, oc *outputCapture) {
	t.Helper()
	rec, err := events.Open(t.TempDir(), "oc")
	if err != nil {
		t.Fatal(err)
	}
	var o, e bytes.Buffer
	oc = newOutputCapture(rec, &o, &e)
	fn(oc.stdout, oc.stderr)
	oc.Flush()
	rec.Close()
	events.Read(rec.Path(), func(line []byte) bool { ev = append(ev, parseLine(t, line)); return true })
	return o.String(), e.String(), ev, oc
}

func lines(ev []map[string]any, stream string) []string {
	var out []string
	for _, e := range find(ev, "guest_output") {
		if e["stream"] == stream {
			out = append(out, e["line"].(string))
		}
	}
	return out
}

func TestOutputCaptureSplitsLinesAndPassesThrough(t *testing.T) {
	o, e, ev, _ := capture(t, func(out, errw *lineTee) {
		out.Write([]byte("hel"))
		out.Write([]byte("lo\nwor"))
		out.Write([]byte("ld\r\nthree\n\nlast-no-newline"))
		errw.Write([]byte("oops\n"))
	})
	if o != "hello\nworld\r\nthree\n\nlast-no-newline" || e != "oops\n" {
		t.Errorf("passthrough altered the bytes: %q / %q", o, e)
	}
	got := lines(ev, "stdout")
	want := []string{"hello", "world", "three", "", "last-no-newline"} // \r stripped, partial last line flushed
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("stdout lines = %q, want %q", got, want)
	}
	if got := lines(ev, "stderr"); len(got) != 1 || got[0] != "oops" {
		t.Errorf("stderr lines = %q", got)
	}
}

func TestOutputCaptureLongLineAndJSON(t *testing.T) {
	long := strings.Repeat("x", maxOutputLine*2+10)
	_, _, ev, _ := capture(t, func(out, _ *lineTee) {
		out.Write([]byte(long + "\n"))
		out.Write([]byte(`{"level":"info","msg":"hi","n":3}` + "\n"))
		out.Write([]byte(`{not json` + "\n"))
	})
	var chunks, partials int
	for _, e := range find(ev, "guest_output") {
		if l, _ := e["line"].(string); strings.HasPrefix(l, "xxx") {
			chunks += len(l)
			if e["partial"] == true {
				partials++
			}
		}
	}
	if chunks != len(long) || partials != 2 {
		t.Errorf("long line: %d bytes captured in %d partial chunks (want %d, 2)", chunks, partials, len(long))
	}
	var withJSON, without int
	for _, e := range find(ev, "guest_output") {
		if j, ok := e["json"].(map[string]any); ok {
			withJSON++
			if j["msg"] != "hi" {
				t.Errorf("json: %v", j)
			}
		} else if strings.HasPrefix(e["line"].(string), "{not") {
			without++
		}
	}
	if withJSON != 1 || without != 1 {
		t.Errorf("json detection: %d valid, %d invalid kept as text", withJSON, without)
	}
}

func TestOutputCaptureBudget(t *testing.T) {
	line := strings.Repeat("y", 1000) + "\n"
	var written int
	o, _, ev, oc := capture(t, func(out, _ *lineTee) {
		// Spend the whole budget, then keep writing.
		for i := 0; i < maxOutputBytes/1001+50; i++ {
			out.Write([]byte(line))
			written += len(line)
		}
	})
	if len(o) != written {
		t.Fatalf("terminal output must be complete: %d of %d bytes", len(o), written)
	}
	if oc.Dropped() <= 0 {
		t.Error("expected dropped bytes once the budget is spent")
	}
	if n := len(find(ev, "guest_output")); n == 0 || n >= maxOutputBytes/1001+50 {
		t.Errorf("captured %d events", n)
	}
}

func TestRunRecordsGuestOutput(t *testing.T) {
	// The telemetry guest prints "name value" lines to stdout.
	p := guestPackage(t, "telemetry", `{"name":"out","entry":"main.wasm","limits":{"timeout_seconds":30}}`)
	rec, err := events.Open(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	var so, se bytes.Buffer
	Run(context.Background(), p, gpu.NewFake(), Config{Rec: rec}, &so, &se, nil)
	rec.Close()
	var ev []map[string]any
	events.Read(rec.Path(), func(line []byte) bool { ev = append(ev, parseLine(t, line)); return true })

	got := lines(ev, "stdout")
	if len(got) == 0 || got[0] != "ok_fields 0" {
		t.Fatalf("stdout events = %q", got)
	}
	if strings.Join(got, "\n")+"\n" != so.String() {
		t.Errorf("captured lines differ from what the terminal received:\n%q\n%q", strings.Join(got, "\n")+"\n", so.String())
	}
	if strings.Contains(se.String(), "event log") || len(lines(ev, "stderr")) != 0 {
		t.Errorf("host messages must not appear as guest output: %q", lines(ev, "stderr"))
	}

	// With capture disabled the terminal output is identical but nothing is recorded.
	rec2, _ := events.Open(t.TempDir(), "off")
	var so2, se2 bytes.Buffer
	Run(context.Background(), p, gpu.NewFake(), Config{Rec: rec2, NoOutputCapture: true}, &so2, &se2, nil)
	rec2.Close()
	var n int
	events.Read(rec2.Path(), func(line []byte) bool {
		if parseLine(t, line)["type"] == "guest_output" {
			n++
		}
		return true
	})
	if n != 0 || so2.String() != so.String() {
		t.Errorf("NoOutputCapture: %d events, terminal same=%v", n, so2.String() == so.String())
	}
}
