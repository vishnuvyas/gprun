package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"regexp/syntax"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"gpurun/internal/store"
	"gpurun/internal/web/api"
)

// Job logs. The server already keeps everything a log viewer needs: the worker forwards every run-log
// event (guest stdout/stderr lines as guest_output, structured guest logs as guest_log, lifecycle and
// heartbeat events) through its bounded live queue, and the server persists each one in the job's
// event log (DIST.md section 1, "Events"; section 12 for the retention tied to --keep-weeks). So the
// log API is a filtered view over those events: nothing extra is forwarded or stored. The caps are the
// existing ones: 200k guest output/log events per run (events.DefaultMaxBounded), 8 KiB per output
// line (longer lines arrive as `partial` chunks), 32 MiB of captured output, and a bounded
// non-blocking queue that drops the newest guest lines under backpressure (reported as events_dropped).

const (
	defaultLogLimit = 500
	maxLogLimit     = 5000
	maxLineText     = 16 << 10
	maxEventText    = 400
	scanCap         = 400_000 // events examined per request
	scanBudget      = 3 * time.Second
	maxRegexLen     = 512
	maxRegexInsts   = 4000
)

// LogLine is one line of GET /api/v1/jobs/{id}/log.
type LogLine struct {
	Seq    uint64  `json:"seq"`
	TS     *string `json:"ts"`
	Stream string  `json:"stream"` // stdout | stderr | log | event
	Level  *string `json:"level"`
	Text   string  `json:"text"`
}

type logResponse struct {
	Lines      []LogLine `json:"lines"`
	NextSeq    uint64    `json:"next_seq"`
	Truncated  bool      `json:"truncated"` // more pages are available: pass next_seq as from
	Capped     bool      `json:"capped"`    // the log itself is incomplete (worker dropped events/output)
	TotalLines uint64    `json:"total_lines"`
	HasMore    bool      `json:"has_more"` // same as truncated (older name)
}

type logReader struct {
	s     *Server
	cache *summaryCache
}

// ---- text handling ----

// sanitize makes event text safe to show as plain text: invalid UTF-8 is replaced, ANSI escape
// sequences are removed, and other control characters (except tab) become their Unicode "control
// picture" (U+2400...), so nothing in a log can move a cursor or rewrite earlier output.
func sanitize(s string) string {
	if len(s) > maxLineText {
		n := maxLineText
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
		s = s[:n] + "..."
	}
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "�")
	}
	if !strings.ContainsAny(s, "\x1b\x00\x01\x02\x03\x04\x05\x06\x07\x08\x0b\x0c\x0d\x0e\x0f\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1c\x1d\x1e\x1f\x7f\u0080\u009b") {
		return s
	}
	var b strings.Builder
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case r == 0x1b:
			i = skipEscape(rs, i)
		case r == 0x9b: // 8-bit CSI
			i = skipCSI(rs, i+1)
		case r == '\t':
			b.WriteRune(r)
		case r < 0x20:
			b.WriteRune(0x2400 + r)
		case r == 0x7f:
			b.WriteRune(0x2421)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// skipEscape returns the index of the last rune of the escape sequence starting at rs[i] (ESC).
func skipEscape(rs []rune, i int) int {
	if i+1 >= len(rs) {
		return i
	}
	switch rs[i+1] {
	case '[': // CSI: parameters, intermediates, final byte
		return skipCSI(rs, i+2)
	case ']', 'P', '^', '_', 'X': // OSC, DCS, PM, APC, SOS: until BEL or ST (ESC \)
		for j := i + 2; j < len(rs); j++ {
			if rs[j] == 0x07 {
				return j
			}
			if rs[j] == 0x1b && j+1 < len(rs) && rs[j+1] == '\\' {
				return j + 1
			}
		}
		return len(rs) - 1
	case '(', ')', '*', '+', '#', '%': // charset selection etc.: one more byte
		return min(i+2, len(rs)-1)
	}
	return i + 1 // two-byte sequence (ESC c, ESC 7, ESC M ...)
}

func skipCSI(rs []rune, j int) int {
	for ; j < len(rs); j++ {
		r := rs[j]
		switch {
		case r >= 0x40 && r <= 0x7e: // final byte
			return j
		case r >= 0x20 && r <= 0x3f: // parameter and intermediate bytes
		default: // malformed: stop before the offending character
			return j - 1
		}
	}
	return len(rs) - 1
}

type evJSON struct {
	TS        string          `json:"ts"`
	Time      string          `json:"time"`
	Type      string          `json:"type"`
	Stream    string          `json:"stream"`
	Line      string          `json:"line"`
	Partial   bool            `json:"partial"`
	Level     string          `json:"level"`
	Msg       string          `json:"msg"`
	Fields    json.RawMessage `json:"fields"`
	Truncated bool            `json:"truncated"`
}

func eventType(js []byte) string {
	head := js
	if len(head) > 200 {
		head = head[:200]
	}
	const key = `"type":"`
	i := bytes.Index(head, []byte(key))
	if i < 0 {
		return ""
	}
	rest := head[i+len(key):]
	j := bytes.IndexByte(rest, '"')
	if j < 0 {
		return ""
	}
	return string(rest[:j])
}

func isBulkType(t string) bool {
	switch t {
	case "guest_output", "guest_log", "guest_heartbeat", "host_heartbeat":
		return true
	}
	return false
}

// lineOf renders one stored event as a log line.
func lineOf(ev store.Event) LogLine {
	var e evJSON
	ln := LogLine{Seq: ev.Seq - 1, Stream: "event"} // dense, 0-based: line N is the Nth stored event
	if err := json.Unmarshal(ev.JSON, &e); err != nil {
		ln.Text = sanitize(string(ev.JSON))
		return ln
	}
	ts := e.TS
	if ts == "" {
		ts = e.Time
	}
	if ts != "" {
		ln.TS = &ts
	}
	switch e.Type {
	case "guest_output":
		ln.Stream = "stdout"
		if e.Stream == "stderr" {
			ln.Stream = "stderr"
		}
		ln.Text = sanitize(e.Line)
	case "guest_log":
		ln.Stream = "log"
		lvl := strings.ToLower(e.Level)
		if lvl != "" {
			ln.Level = &lvl
		}
		t := e.Msg
		if len(e.Fields) > 0 && string(e.Fields) != "null" {
			t += " " + compactJSON(e.Fields, 400)
		}
		if e.Truncated {
			t += " [message truncated by the host]"
		}
		ln.Text = sanitize(t)
	default:
		ln.Text = sanitize(eventText(ev.JSON, e.Type))
	}
	return ln
}

func compactJSON(raw []byte, max int) string {
	var b bytes.Buffer
	if json.Compact(&b, raw) != nil {
		b.Reset()
		b.Write(raw)
	}
	s := b.String()
	if len(s) > max {
		s = s[:max] + "..."
	}
	return s
}

// eventText summarises a non-log event: "type key=value ...", capped.
func eventText(raw []byte, typ string) string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]json.RawMessage
	if err := dec.Decode(&m); err != nil {
		return string(raw)
	}
	str := func(k string) string {
		var s string
		if v, ok := m[k]; ok && json.Unmarshal(v, &s) == nil {
			return s
		}
		return ""
	}
	if typ == "job_state" {
		t := "job_state " + str("status")
		if w := str("worker"); w != "" {
			t += " on " + w
		}
		if v, ok := m["attempt"]; ok && string(v) != "0" {
			t += " (attempt " + string(v) + ")"
		}
		if r := str("reason"); r != "" {
			t += ": " + r
		}
		if v, ok := m["exit_code"]; ok {
			t += " exit=" + string(v)
		}
		if v, ok := m["events_dropped"]; ok {
			t += " events_dropped=" + string(v)
		}
		return capText(t)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		switch k {
		case "ts", "time", "type", "seq", "run":
		default:
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var b strings.Builder
	if typ == "" {
		typ = "event"
	}
	b.WriteString(typ)
	for _, k := range keys {
		v := m[k]
		b.WriteByte(' ')
		b.WriteString(k)
		b.WriteByte('=')
		var s string
		if json.Unmarshal(v, &s) == nil {
			if strings.ContainsAny(s, " \t\"") || s == "" {
				b.WriteString(strconv.Quote(s))
			} else {
				b.WriteString(s)
			}
		} else {
			b.WriteString(compactJSON(v, 120))
		}
		if b.Len() > maxEventText {
			break
		}
	}
	return capText(b.String())
}

func capText(s string) string {
	if len(s) > maxEventText {
		return s[:maxEventText] + "..."
	}
	return s
}

// ---- filters ----

type logFilter struct {
	streams map[string]bool
	q       string
	fold    bool
	re      *regexp.Regexp
}

var validStreams = map[string]bool{"stdout": true, "stderr": true, "log": true, "event": true}

// compileRegex compiles an RE2 pattern with limits on its length and compiled size. Go's regexp is
// linear-time (no backtracking), so a hostile pattern cannot take exponential time; the size guard
// bounds the work per character and the scan loops are bounded by scanBudget.
func compileRegex(pat string, fold bool) (*regexp.Regexp, error) {
	if len(pat) > maxRegexLen {
		return nil, fmt.Errorf("regex longer than %d characters", maxRegexLen)
	}
	flags := syntax.Perl
	re, err := syntax.Parse(pat, flags)
	if err != nil {
		return nil, fmt.Errorf("invalid regex: %v", err)
	}
	prog, err := syntax.Compile(re.Simplify())
	if err != nil {
		return nil, fmt.Errorf("invalid regex: %v", err)
	}
	if len(prog.Inst) > maxRegexInsts {
		return nil, fmt.Errorf("regex too complex (%d instructions, limit %d)", len(prog.Inst), maxRegexInsts)
	}
	if fold {
		pat = "(?i)" + pat
	}
	return regexp.Compile(pat)
}

func parseLogFilter(r *http.Request) (*logFilter, error) {
	q := r.URL.Query()
	f := &logFilter{streams: map[string]bool{}, q: q.Get("q"), fold: q.Get("case") != "1"}
	for _, st := range queryList(r, "stream") {
		if !validStreams[st] {
			return nil, fmt.Errorf("unknown stream %q (want stdout, stderr, log, event)", st)
		}
		f.streams[st] = true
	}
	if len(f.streams) == 0 {
		for st := range validStreams {
			f.streams[st] = true
		}
	}
	if len(f.q) > 1024 {
		return nil, errors.New("q is longer than 1024 characters")
	}
	if q.Get("regex") == "1" && f.q != "" {
		re, err := compileRegex(f.q, f.fold)
		if err != nil {
			return nil, err
		}
		f.re = re
	} else if f.fold {
		f.q = strings.ToLower(f.q)
	}
	return f, nil
}

func (f *logFilter) match(l *LogLine) bool {
	if !f.streams[l.Stream] {
		return false
	}
	switch {
	case f.re != nil:
		return f.re.MatchString(l.Text)
	case f.q == "":
		return true
	case f.fold:
		return strings.Contains(strings.ToLower(l.Text), f.q)
	}
	return strings.Contains(l.Text, f.q)
}

var errStopScan = errors.New("stop scan")

// scan reads events after `from`, calling emit for each line that passes the filter, until limit
// lines were emitted, the scan cap or time budget is reached, or the log ends. It returns the last
// event seq examined and whether it stopped early.
func (lr *logReader) scan(ctx context.Context, id string, from uint64, f *logFilter, limit int, emit func(LogLine) error) (next uint64, stoppedEarly bool, err error) {
	next = from
	deadline := time.Now().Add(scanBudget)
	n, emitted := 0, 0
	// Skip parsing the guest_output/guest_log events entirely when their streams are not wanted.
	wantOut := f.streams["stdout"] || f.streams["stderr"]
	wantLog := f.streams["log"]
	wantEvt := f.streams["event"]
	_, rerr := lr.s.srv.ReadJobEvents(id, from, func(ev store.Event) error {
		next = ev.Seq
		if n++; n > scanCap || (n%256 == 0 && (time.Now().After(deadline) || ctx.Err() != nil)) {
			stoppedEarly = true
			return errStopScan
		}
		switch t := eventType(ev.JSON); {
		case t == "guest_output" && !wantOut, t == "guest_log" && !wantLog:
			return nil
		case !isBulkType(t) && !wantEvt:
			return nil
		}
		ln := lineOf(ev)
		if !f.match(&ln) {
			return nil
		}
		if err := emit(ln); err != nil {
			return err
		}
		if emitted++; emitted >= limit {
			stoppedEarly = true
			return errStopScan
		}
		return nil
	})
	if errors.Is(rerr, errStopScan) {
		rerr = nil
	}
	return next, stoppedEarly, rerr
}

// tailTruncated reports whether the run's log is known to be incomplete: events or output bytes were
// dropped at the worker (run_end and the final job_state are the last events of a finished job).
func (lr *logReader) tailTruncated(id string, last uint64) bool {
	after := uint64(0)
	if last > 200 {
		after = last - 200
	}
	trunc := false
	lr.s.srv.ReadJobEvents(id, after, func(ev store.Event) error {
		switch eventType(ev.JSON) {
		case "run_end":
			var e struct {
				Dropped uint64 `json:"dropped_events"`
				Out     uint64 `json:"output_dropped_bytes"`
			}
			if json.Unmarshal(ev.JSON, &e) == nil && (e.Dropped > 0 || e.Out > 0) {
				trunc = true
			}
		case "job_state":
			var e struct {
				Dropped uint64 `json:"events_dropped"`
			}
			if json.Unmarshal(ev.JSON, &e) == nil && e.Dropped > 0 {
				trunc = true
			}
		}
		return nil
	})
	return trunc
}

func (s *Server) handleLog(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	last, _, _, ok := s.srv.JobEventState(id)
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "no such job")
		return
	}
	limit, err := queryInt(r, "limit", defaultLogLimit, maxLogLimit)
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	if limit == 0 {
		limit = defaultLogLimit
	}
	from, err := queryUint(r, "from")
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	f, err := parseLogFilter(r)
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	resp := logResponse{Lines: []LogLine{}, TotalLines: last}
	next, more, err := s.logs.scan(r.Context(), id, from, f, limit, func(l LogLine) error {
		resp.Lines = append(resp.Lines, l)
		return nil
	})
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "not_found", "no such job")
			return
		}
		s.log.Error("read log", "job", id, "err", err)
		writeErr(w, http.StatusInternalServerError, "internal", "could not read the log")
		return
	}
	resp.NextSeq, resp.HasMore = next, more
	resp.Truncated = more
	resp.Capped = s.logs.tailTruncated(id, last)
	writeJSON(w, http.StatusOK, resp)
}

func queryUint(r *http.Request, name string) (uint64, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		return 0, errors.New(name + " must be a non-negative integer")
	}
	return n, nil
}

// handleLogStream is the SSE tail: `event: line` per matching line (id = seq), `event: end` when the
// job has finished and everything was sent, heartbeat comments every 15 s. A slow client only blocks
// its own goroutine, and is dropped when it does not read for 30 s.
func (s *Server) handleLogStream(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, _, _, ok := s.srv.JobEventState(id); !ok {
		writeErr(w, http.StatusNotFound, "not_found", "no such job")
		return
	}
	f, err := parseLogFilter(r)
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	from, err := queryUint(r, "from")
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	if h := r.Header.Get("Last-Event-ID"); h != "" {
		if n, err := strconv.ParseUint(h, 10, 64); err == nil && n+1 > from { // id = line index; resume after it
			from = n + 1
		}
	}
	release, ok := s.hub.acquire(clientIP(r))
	if !ok {
		w.Header().Set("Retry-After", "5")
		writeErr(w, http.StatusTooManyRequests, "too_many_streams", "too many open live connections")
		return
	}
	defer release()
	sse := startSSE(w)
	if sse == nil {
		writeErr(w, http.StatusInternalServerError, "internal", "streaming is not supported here")
		return
	}
	ctx := r.Context()
	expired, stopExp := s.expiry(r)
	defer stopExp()
	heartbeat := time.NewTicker(s.cfg.heartbeat())
	defer heartbeat.Stop()
	cur := from
	for {
		last, terminal, notify, ok := s.srv.JobEventState(id)
		if !ok {
			sse.event("end", "", map[string]any{"reason": "deleted", "next_seq": cur})
			return
		}
		for cur < last {
			next, more, err := s.logs.scan(ctx, id, cur, f, 200, func(l LogLine) error {
				return sse.event("line", strconv.FormatUint(l.Seq, 10), l)
			})
			if err != nil {
				return // client gone or store error: the client reconnects with Last-Event-ID
			}
			cur = next
			if !more {
				break
			}
		}
		if terminal && cur >= last {
			sse.event("end", "", map[string]any{"reason": "job finished", "next_seq": cur})
			return
		}
		select {
		case <-notify:
		case <-heartbeat.C:
			if sse.comment("hb") != nil {
				return
			}
		case <-ctx.Done():
			return
		case <-s.srv.Closing():
			return
		case <-expired:
			sse.event("end", "", map[string]any{"reason": "session expired", "next_seq": cur})
			return
		}
	}
}

// ---- per-job summary (detail page) ----

// evSummary is what the job detail derives from the whole event stream: the lifecycle events (a
// capped subset: everything except guest output/logs/heartbeats) and the run's metrics. It is kept
// per job and updated incrementally, so a finished job is scanned once and a running one only for its
// new events.
type evSummary struct {
	mu   sync.Mutex
	last uint64

	head, tail []api.EventView // first headCap and last tailCap lifecycle events
	lifecycle  int

	runEnd     map[string]any
	heartbeat  []byte // latest host_heartbeat (live counters of a running job)
	compileMs  *float64
	inputBytes uint64
	inputSrc   map[string]int
	dropped    uint64
	outDropped uint64
	truncated  bool
	incomplete bool
}

const (
	headCap = 100
	tailCap = 300
)

func (e *evSummary) addLifecycle(v api.EventView) {
	e.lifecycle++
	if len(e.head) < headCap {
		e.head = append(e.head, v)
		return
	}
	e.tail = append(e.tail, v)
	if len(e.tail) > 2*tailCap {
		e.tail = append(e.tail[:0:0], e.tail[len(e.tail)-tailCap:]...)
	}
}

func (e *evSummary) lifecycleEvents() ([]api.EventView, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := append([]api.EventView{}, e.head...)
	tail := e.tail
	if len(tail) > tailCap {
		tail = tail[len(tail)-tailCap:]
	}
	out = append(out, tail...)
	return out, e.lifecycle > len(out)
}

type summaryCache struct {
	mu  sync.Mutex
	max int
	m   map[string]*evSummary
	lru []string
}

func newSummaryCache(max int) *summaryCache {
	return &summaryCache{max: max, m: map[string]*evSummary{}}
}

func (c *summaryCache) get(id string) *evSummary {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.m[id]; e != nil {
		for i, x := range c.lru {
			if x == id {
				c.lru = append(append(c.lru[:i:i], c.lru[i+1:]...), id)
				break
			}
		}
		return e
	}
	e := &evSummary{inputSrc: map[string]int{}}
	c.m[id] = e
	c.lru = append(c.lru, id)
	if len(c.lru) > c.max {
		delete(c.m, c.lru[0])
		c.lru = c.lru[1:]
	}
	return e
}

// summarize brings the job's summary up to date and returns it.
func (lr *logReader) summarize(id, status string) *evSummary {
	e := lr.cache.get(id)
	e.mu.Lock()
	defer e.mu.Unlock()
	deadline := time.Now().Add(scanBudget + 2*time.Second)
	n := 0
	e.incomplete = false
	_, err := lr.s.srv.ReadJobEvents(id, e.last, func(ev store.Event) error {
		if n++; n%256 == 0 && time.Now().After(deadline) {
			e.incomplete = true
			return errStopScan
		}
		e.last = ev.Seq
		typ := eventType(ev.JSON)
		if typ == "guest_output" || typ == "guest_log" || typ == "guest_heartbeat" {
			return nil
		}
		if typ == "host_heartbeat" {
			e.heartbeat = append(e.heartbeat[:0], ev.JSON...)
			return nil
		}
		e.absorb(ev, typ)
		return nil
	})
	if err != nil && !errors.Is(err, errStopScan) && !errors.Is(err, store.ErrNotFound) {
		lr.s.log.Error("summarize events", "job", id, "err", err)
	}
	return e
}

func (e *evSummary) absorb(ev store.Event, typ string) {
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(ev.JSON))
	dec.UseNumber()
	_ = dec.Decode(&m)
	ts, _ := m["ts"].(string)
	if ts == "" {
		ts, _ = m["time"].(string)
	}
	if typ == "" {
		typ = "event"
	}
	e.addLifecycle(api.EventView{Seq: ev.Seq - 1, TS: ts, Type: typ, Text: sanitize(eventText(ev.JSON, typ))})
	switch typ {
	case "run_end":
		e.runEnd = m
		if v := num(m["dropped_events"]); v > 0 {
			e.dropped, e.truncated = uint64(v), true
		}
		if v := num(m["output_dropped_bytes"]); v > 0 {
			e.outDropped, e.truncated = uint64(v), true
		}
	case "guest_start":
		if v, ok := m["compile_ms"]; ok {
			f := num(v)
			e.compileMs = &f
		}
	case "input_source":
		e.inputBytes += uint64(num(m["bytes"]))
		if s, _ := m["source"].(string); s != "" {
			e.inputSrc[s]++
		}
	case "job_state":
		if v := num(m["events_dropped"]); v > 0 {
			e.dropped, e.truncated = max(e.dropped, uint64(v)), true
		}
	}
}

func num(v any) float64 {
	switch x := v.(type) {
	case json.Number:
		f, _ := x.Float64()
		return f
	case float64:
		return x
	}
	return 0
}

// metrics is what the system recorded about the run: the host's call counters (run_end, or the latest
// heartbeat while the job runs), input staging and drop counters. The four contract keys are always
// present (null when nothing was recorded).
//
//	gpu_seconds      time the guest spent blocked in `sync` and `buffer_read`: a lower bound of GPU busy time
//	dispatches       calls of the `dispatch` import
//	bytes_uploaded   bytes the guest wrote into GPU buffers (buffer_write)
//	bytes_downloaded bytes the guest read back from GPU buffers (buffer_read)
//	peak_memory_bytes  not recorded by the runtime: always null
func (e *evSummary) metrics(gpuJob bool) api.Metrics {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := api.Metrics{"gpu_seconds": nil, "dispatches": nil, "bytes_uploaded": nil, "bytes_downloaded": nil, "peak_memory_bytes": nil}
	var stats map[string]any
	if e.runEnd != nil {
		stats, _ = e.runEnd["stats"].(map[string]any)
		if v, ok := e.runEnd["elapsed_ms"]; ok {
			out["elapsed_s"] = num(v) / 1000
		}
		out["source"] = "run_end"
	} else if len(e.heartbeat) > 0 {
		var hb map[string]any
		if json.Unmarshal(e.heartbeat, &hb) == nil {
			stats, _ = hb["gpu"].(map[string]any)
			if v, ok := hb["elapsed_ms"]; ok {
				out["elapsed_s"] = num(v) / 1000
			}
			out["source"] = "host_heartbeat (live)"
		}
	}
	if stats != nil {
		ops, _ := stats["ops"].(map[string]any)
		op := func(name string) (calls, ms float64, ok bool) {
			o, _ := ops[name].(map[string]any)
			if o == nil {
				return 0, 0, false
			}
			return num(o["calls"]), num(o["total_ms"]), true
		}
		if gpuJob || len(ops) > 0 {
			d, _, _ := op("dispatch")
			_, syncMs, _ := op("sync")
			_, readMs, _ := op("buffer_read")
			out["dispatches"] = uint64(d)
			out["gpu_seconds"] = (syncMs + readMs) / 1000
			out["bytes_uploaded"] = uint64(num(stats["bytes_written"]))
			out["bytes_downloaded"] = uint64(num(stats["bytes_read"]))
		}
		out["guest_heartbeats"] = uint64(num(stats["guest_heartbeats"]))
		out["host_errors"] = uint64(num(stats["errors"]))
		if len(ops) > 0 {
			out["ops"] = ops
		}
	}
	if e.compileMs != nil {
		out["compile_s"] = *e.compileMs / 1000
	}
	if len(e.inputSrc) > 0 {
		out["input_bytes_fetched"] = e.inputBytes
		out["input_sources"] = e.inputSrc
	}
	if e.dropped > 0 {
		out["events_dropped"] = e.dropped
	}
	if e.outDropped > 0 {
		out["output_dropped_bytes"] = e.outDropped
	}
	if e.truncated {
		out["log_truncated"] = true
	}
	if e.incomplete {
		out["incomplete_scan"] = true
	}
	return out
}
