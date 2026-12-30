package web

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"gpurun/internal/pb"
)

func TestSanitize(t *testing.T) {
	cases := map[string]string{
		"plain text":                                 "plain text",
		"\x1b[31mred\x1b[0m done":                    "red done",
		"\x1b[1;38;5;196mbold\x1b[m":                 "bold",
		"a\x1b]0;window title\x07b":                  "ab",
		"a\x1b]8;;http://x\x1b\\link\x1b]8;;\x1b\\b": "alinkb",
		"cursor\x1b[2K\x1b[1Gback":                   "cursorback",
		"tab\tkept":                                  "tab\tkept",
		"bell\x07 nul\x00 bs\x08":                    "bell\u2407 nul\u2400 bs\u2408",
		"cr\rlf-less":                                "cr\u240dlf-less",
		"bad utf8 \xff\xfe ok":                       "bad utf8 \uFFFD ok",
		"esc at end \x1b":                            "esc at end ",
		"unterminated \x1b[31":                       "unterminated ",
		"charset \x1b(B ok":                          "charset  ok",
		"del\x7f":                                    "del\u2421",
		"héllo wörld ✓":                              "héllo wörld ✓",
		"\x1b[31m\x1b[0m":                            "",
	}
	for in, want := range cases {
		if got := sanitize(in); got != want {
			t.Errorf("sanitize(%q) = %q, want %q", in, got, want)
		}
	}
	long := sanitize(strings.Repeat("é", maxLineText))
	if len(long) > maxLineText+8 || !utf8.ValidString(long) || !strings.HasSuffix(long, "...") {
		t.Errorf("long line: %d bytes valid=%v", len(long), utf8.ValidString(long))
	}
	for _, s := range []string{sanitize("\x1b[31m" + strings.Repeat("x", 100)), sanitize(strings.Repeat("\x1b", 1000))} {
		if strings.ContainsRune(s, 0x1b) {
			t.Error("escape survived")
		}
	}
}

func TestRegexGuards(t *testing.T) {
	good := []string{`error|warn`, `^step \d+/\d+$`, `(?i)loss=[0-9.]+`, `a{1,100}`}
	for _, p := range good {
		if _, err := compileRegex(p, false); err != nil {
			t.Errorf("%q rejected: %v", p, err)
		}
	}
	bad := []string{`(`, `[`, `\1`, strings.Repeat("a", maxRegexLen+1), `((a{1000}){1000}){1000}`, `(((((a{100}){100}){100}){100}){100}){100}`}
	for _, p := range bad {
		if _, err := compileRegex(p, false); err == nil {
			t.Errorf("%q accepted", p[:min(len(p), 30)])
		}
	}
	// RE2 is linear: the classic catastrophic pattern finishes at once
	re, err := compileRegex(`(a+)+$`, false)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	re.MatchString(strings.Repeat("a", 5000) + "b")
	if time.Since(start) > 2*time.Second {
		t.Errorf("regex took %v", time.Since(start))
	}
}

type logResp struct {
	Lines []struct {
		Seq    uint64  `json:"seq"`
		TS     *string `json:"ts"`
		Stream string  `json:"stream"`
		Level  *string `json:"level"`
		Text   string  `json:"text"`
	} `json:"lines"`
	NextSeq    uint64 `json:"next_seq"`
	Truncated  bool   `json:"truncated"`
	Capped     bool   `json:"capped"`
	TotalLines uint64 `json:"total_lines"`
	HasMore    bool   `json:"has_more"`
}

func (h *httpc) log(id, q string) logResp {
	h.t.Helper()
	var r logResp
	h.getJSON("/api/v1/jobs/"+id+"/log?"+q, &r)
	return r
}

// logJob runs a job whose worker prints the given output, and returns its id (still running unless finish).
func logJob(t *testing.T, e *env, w *fw, finish bool) (string, *pb.JobOffer) {
	t.Helper()
	id := e.submit(func(sp *pb.JobSpec) { sp.Name = "logger" })
	o := w.offer()
	w.run(o)
	w.output(o, "stdout", "step 1/3 loss=0.9")
	w.output(o, "stderr", "warning: slow \x1b[33mdisk\x1b[0m")
	w.output(o, "stdout", "step 2/3 loss=0.5")
	w.event(o, `{"ts":"2026-03-01T10:00:00.5Z","type":"guest_log","level":"info","msg":"checkpointing","fields":{"step":2}}`)
	w.event(o, `{"ts":"2026-03-01T10:00:01Z","type":"guest_log","level":"error","msg":"disk almost full"}`)
	w.event(o, `{"ts":"2026-03-01T10:00:02Z","type":"guest_heartbeat","step":2,"total":3}`)
	b, _ := json.Marshal(map[string]any{"type": "guest_output", "stream": "stdout", "line": "bad bytes \xff\xfe here", "partial": true})
	w.event(o, string(b))
	w.output(o, "stdout", "step 3/3 loss=0.1")
	if finish {
		w.event(o, `{"ts":"2026-03-01T10:00:05Z","type":"run_end","exit_code":0,"reason":"ok","elapsed_ms":4200,"stats":{"ops":{"dispatch":{"calls":40,"total_ms":12.5},"sync":{"calls":3,"total_ms":2000},"buffer_read":{"calls":2,"total_ms":500}},"bytes_written":4096,"bytes_read":1024,"errors":0,"guest_heartbeats":5}}`)
		w.result(o, 0, "ok")
	}
	return id, o
}

func TestLogEndpoint(t *testing.T) {
	e := newEnv(t)
	c := e.http(tokView)
	w := e.worker("wa", "alpha", caps(2, 0))
	id, _ := logJob(t, e, w, true)
	eventually(t, 5*time.Second, "finished", func() bool { return c.job(id).Job.EndedAt != nil })

	all := c.log(id, "")
	if all.TotalLines < 12 || all.HasMore || all.Truncated || all.Capped {
		t.Errorf("all: total %d more %v truncated %v", all.TotalLines, all.HasMore, all.Truncated)
	}
	var texts []string
	last := uint64(0)
	for i, l := range all.Lines {
		if l.Seq != uint64(i) { // dense and 0-based: line N is at index N
			t.Errorf("line %d has seq %d", i, l.Seq)
		}
		last = l.Seq
		texts = append(texts, l.Stream+"|"+l.Text)
		if !utf8.ValidString(l.Text) || strings.ContainsRune(l.Text, 0x1b) {
			t.Errorf("unsafe text %q", l.Text)
		}
	}
	joined := strings.Join(texts, "\n")
	for _, want := range []string{
		"stdout|step 1/3 loss=0.9", "stderr|warning: slow disk", `log|checkpointing {"step":2}`, "log|disk almost full",
		"stdout|bad bytes \uFFFD\uFFFD here", "event|job_state RUNNING", "event|run_end ", "event|job_state SUCCEEDED",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("log lacks %q:\n%s", want, joined)
		}
	}
	if all.NextSeq != last+1 || all.NextSeq != all.TotalLines {
		t.Errorf("next_seq %d, last line %d, total %d", all.NextSeq, last, all.TotalLines)
	}
	// levels and timestamps
	for _, l := range all.Lines {
		if l.Stream == "log" && (l.Level == nil || (*l.Level != "info" && *l.Level != "error")) {
			t.Errorf("log line level: %+v", l)
		}
		if l.Stream == "stdout" && l.Level != nil {
			t.Errorf("stdout has a level: %+v", l)
		}
		if l.Stream == "log" && (l.TS == nil || !strings.HasPrefix(*l.TS, "2026-03-01T10:00")) {
			t.Errorf("log ts: %+v", l.TS)
		}
	}
	// streams
	for q, want := range map[string]int{"stream=stderr": 1, "stream=stdout": 4, "stream=log": 2, "stream=stdout,stderr": 5, "stream=stdout,log": 6} {
		if got := len(c.log(id, q).Lines); got != want {
			t.Errorf("%s: %d lines, want %d", q, got, want)
		}
	}
	// paging with from/limit: contiguous, no duplicates
	var seen []uint64
	from := uint64(0)
	for i := 0; i < 20; i++ {
		r := c.log(id, fmt.Sprintf("limit=3&from=%d", from))
		for _, l := range r.Lines {
			seen = append(seen, l.Seq)
		}
		from = r.NextSeq
		if !r.HasMore {
			break
		}
	}
	if len(seen) != len(all.Lines) {
		t.Errorf("paged %d lines, all %d", len(seen), len(all.Lines))
	}
	// plain search: case-insensitive by default, exact with case=1; special characters are literal
	if got := len(c.log(id, "q=LOSS").Lines); got != 3 {
		t.Errorf("q=LOSS: %d", got)
	}
	if got := len(c.log(id, "q=LOSS&case=1").Lines); got != 0 {
		t.Errorf("q=LOSS&case=1: %d", got)
	}
	if got := len(c.log(id, "q="+url.QueryEscape("loss=0.")).Lines); got != 3 {
		t.Errorf("literal dot: %d", got)
	}
	if got := len(c.log(id, "q="+url.QueryEscape("step 1/3")+"&stream=stdout").Lines); got != 1 {
		t.Errorf("q + stream: %d", got)
	}
	// regex
	if got := c.log(id, "regex=1&stream=stdout&q="+url.QueryEscape(`^step [12]/3 loss=0\.[59]$`)).Lines; len(got) != 2 {
		t.Errorf("regex: %v", got)
	}
	if got := len(c.log(id, "regex=1&q="+url.QueryEscape(`^STEP \d`)).Lines); got != 3 {
		t.Errorf("regex is case-insensitive unless case=1: %d", got)
	}
	if got := len(c.log(id, "regex=1&case=1&q="+url.QueryEscape(`^STEP \d`)).Lines); got != 0 {
		t.Errorf("regex case=1: %d", got)
	}
	for _, bad := range []string{"regex=1&q=" + url.QueryEscape("("), "regex=1&q=" + url.QueryEscape(strings.Repeat("a", 600)), "regex=1&q=" + url.QueryEscape(`((a{1000}){1000}){1000}`),
		"stream=bogus", "limit=x", "from=-1", "q=" + strings.Repeat("a", 2000)} {
		if resp, _ := c.get("/api/v1/jobs/" + id + "/log?" + bad); resp.StatusCode != 400 {
			t.Errorf("%.40s: %d", bad, resp.StatusCode)
		}
	}
	if resp, _ := c.get("/api/v1/jobs/nojob/log"); resp.StatusCode != 404 {
		t.Errorf("unknown job: %d", resp.StatusCode)
	}
	if lim := c.log(id, "limit=99999"); len(lim.Lines) != len(all.Lines) {
		t.Error("limit above the cap is clamped, not rejected")
	}
}

func TestLogTruncatedMarker(t *testing.T) {
	e := newEnv(t)
	c := e.http(tokView)
	w := e.worker("wa", "alpha", caps(1, 0))
	id := e.submit(nil)
	o := w.offer()
	w.run(o)
	w.output(o, "stdout", "only line kept")
	w.event(o, `{"type":"run_end","exit_code":0,"reason":"ok","elapsed_ms":10,"dropped_events":250000,"output_dropped_bytes":9999}`)
	w.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_Result{Result: &pb.JobResult{JobId: o.JobId, Attempt: o.Attempt, Reason: "ok", EventsDropped: 12}}})
	eventually(t, 5*time.Second, "finished", func() bool { return c.job(id).Job.EndedAt != nil })
	r := c.log(id, "")
	if !r.Capped || r.Truncated {
		t.Error("capped must be true when the worker dropped events (truncated only means more pages)")
	}
	txt := ""
	for _, l := range r.Lines {
		txt += l.Text + "\n"
	}
	if !strings.Contains(txt, "dropped_events=250000") || !strings.Contains(txt, "events_dropped=12") {
		t.Errorf("the drop counters must be visible in the log itself:\n%s", txt)
	}
	d := c.job(id)
	if d.Metrics["log_truncated"] != true {
		t.Errorf("metrics: %v", d.Metrics)
	}
}

// sseStream parses a text/event-stream body in the background; read pulls parsed events.
type sseStream struct {
	ch chan sseEvent
}

func newSSE(r io.Reader) *sseStream {
	st := &sseStream{ch: make(chan sseEvent, 4096)}
	go func() {
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		var cur sseEvent
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if cur.Name != "" || cur.Data != "" || cur.Comment != "" || cur.Retry != "" {
					st.ch <- cur
				}
				cur = sseEvent{}
			case strings.HasPrefix(line, ":"):
				cur.Comment = strings.TrimSpace(line[1:])
			case strings.HasPrefix(line, "event: "):
				cur.Name = line[7:]
			case strings.HasPrefix(line, "data: "):
				cur.Data = line[6:]
			case strings.HasPrefix(line, "id: "):
				cur.ID = line[4:]
			case strings.HasPrefix(line, "retry: "):
				cur.Retry = line[7:]
			}
		}
		close(st.ch)
	}()
	return st
}

// read returns up to n events, waiting at most timeout in total.
func (st *sseStream) read(n int, timeout time.Duration) (events []sseEvent) {
	deadline := time.After(timeout)
	for len(events) < n {
		select {
		case ev, ok := <-st.ch:
			if !ok {
				return
			}
			events = append(events, ev)
		case <-deadline:
			return
		}
	}
	return
}

// until reads events until pred is true for one (it is included) or the timeout passes.
func (st *sseStream) until(timeout time.Duration, pred func(sseEvent) bool) ([]sseEvent, bool) {
	deadline := time.After(timeout)
	var events []sseEvent
	for {
		select {
		case ev, ok := <-st.ch:
			if !ok {
				return events, false
			}
			events = append(events, ev)
			if pred(ev) {
				return events, true
			}
		case <-deadline:
			return events, false
		}
	}
}

type sseEvent struct{ Name, Data, ID, Comment, Retry string }

func (h *httpc) stream(path string) (*http.Response, func()) {
	h.t.Helper()
	req, _ := http.NewRequest("GET", h.e.ts.URL+path, nil)
	if h.tok != "" {
		req.Header.Set("Authorization", "Bearer "+h.tok)
	}
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	return resp, func() { resp.Body.Close() }
}

func TestLogStreamTail(t *testing.T) {
	e := newEnv(t, envOpts{web: func(c *Config) { c.Heartbeat = 100 * time.Millisecond }})
	c := e.http(tokView)
	w := e.worker("wa", "alpha", caps(1, 0))
	id := e.submit(nil)
	o := w.offer()
	w.run(o)
	w.output(o, "stdout", "before the tail")

	resp, closeFn := c.stream("/api/v1/jobs/" + id + "/log/stream?stream=stdout,stderr")
	defer closeFn()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") || resp.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("headers: %v", resp.Header)
	}
	tail := newSSE(resp.Body)
	got := tail.read(2, 5*time.Second) // retry: + the replayed line
	if len(got) < 2 || got[0].Retry != "3000" || got[1].Name != "line" {
		t.Fatalf("initial events: %+v", got)
	}
	var first LogLine
	json.Unmarshal([]byte(got[1].Data), &first)
	if first.Text != "before the tail" || first.Stream != "stdout" || got[1].ID != strconv.FormatUint(first.Seq, 10) {
		t.Errorf("first line: %+v id %q", first, got[1].ID)
	}
	// live: a new line and a (filtered out) log line, then the end
	w.event(o, `{"type":"guest_log","level":"info","msg":"filtered out by stream"}`)
	w.output(o, "stderr", "live line")
	w.result(o, 0, "ok")
	rest, _ := tail.until(5*time.Second, func(ev sseEvent) bool { return ev.Name == "end" })
	var names []string
	sawLive, sawEnd, sawFiltered := false, false, false
	for _, ev := range rest {
		names = append(names, ev.Name+ev.Comment)
		switch {
		case ev.Name == "line" && strings.Contains(ev.Data, "live line"):
			sawLive = true
		case ev.Name == "line" && strings.Contains(ev.Data, "filtered out"):
			sawFiltered = true
		case ev.Name == "end":
			sawEnd = true
		}
	}
	if !sawLive || !sawEnd || sawFiltered {
		t.Errorf("live=%v end=%v filtered=%v in %v", sawLive, sawEnd, sawFiltered, names)
	}

	// Resume with Last-Event-ID: nothing is repeated.
	req, _ := http.NewRequest("GET", e.ts.URL+"/api/v1/jobs/"+id+"/log/stream?stream=stdout", nil)
	req.Header.Set("Authorization", "Bearer "+tokView)
	req.Header.Set("Last-Event-ID", got[1].ID)
	r2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Body.Close()
	evs, _ := newSSE(r2.Body).until(3*time.Second, func(ev sseEvent) bool { return ev.Name == "end" })
	for _, ev := range evs {
		if ev.Name == "line" && strings.Contains(ev.Data, "before the tail") {
			t.Error("a line at or before Last-Event-ID was sent again")
		}
	}
	// auth and unknown jobs
	if resp, _ := e.http("").get("/api/v1/jobs/" + id + "/log/stream"); resp.StatusCode != 401 {
		t.Errorf("unauthenticated tail: %d", resp.StatusCode)
	}
	if resp, _ := c.get("/api/v1/jobs/none/log/stream"); resp.StatusCode != 404 {
		t.Errorf("unknown job tail: %d", resp.StatusCode)
	}
}

func TestStreamLimits(t *testing.T) {
	e := newEnv(t, envOpts{web: func(c *Config) { c.MaxStreams, c.MaxStreamsPerIP = 3, 2 }})
	c := e.http(tokView)
	var closers []func()
	defer func() {
		for _, f := range closers {
			f()
		}
	}()
	codes := []int{}
	for i := 0; i < 4; i++ {
		resp, cl := c.stream("/api/v1/stream")
		codes = append(codes, resp.StatusCode)
		if resp.StatusCode == 200 {
			newSSE(resp.Body).read(2, time.Second)
		}
		closers = append(closers, cl)
	}
	if fmt.Sprint(codes) != "[200 200 429 429]" {
		t.Errorf("per-address limit: %v", codes)
	}
	// slots are released when a stream closes
	closers[0]()
	closers[1]()
	eventually(t, 5*time.Second, "slot release", func() bool {
		resp, cl := c.stream("/api/v1/stream")
		defer cl()
		return resp.StatusCode == 200
	})
}
