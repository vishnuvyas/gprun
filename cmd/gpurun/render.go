package main

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"gpurun/internal/pb"
)

// eventPrinter renders job events for a human: the guest's own output lines as written, guest
// logs as "[level] msg {fields}", host heartbeats not at all, everything else as one compact line.
type eventPrinter struct {
	stdout, stderr io.Writer
}

func (p *eventPrinter) print(ev *pb.JobEvent) error {
	var m map[string]any
	if err := json.Unmarshal(ev.GetJson(), &m); err != nil {
		fmt.Fprintf(p.stderr, "[event %d] %s\n", ev.GetSeq(), ev.GetJson())
		return nil
	}
	typ, _ := m["type"].(string)
	switch typ {
	case "host_heartbeat":
		return nil
	case "guest_output":
		line, _ := m["line"].(string)
		w := p.stdout
		if s, _ := m["stream"].(string); s == "stderr" {
			w = p.stderr
		}
		if partial, _ := m["partial"].(bool); partial {
			fmt.Fprint(w, line)
		} else {
			fmt.Fprintln(w, line)
		}
	case "guest_log":
		level, _ := m["level"].(string)
		msg, _ := m["msg"].(string)
		out := fmt.Sprintf("[%s] %s", level, msg)
		if f, ok := m["fields"]; ok && f != nil {
			if fm, isMap := f.(map[string]any); !isMap || len(fm) > 0 {
				b, _ := json.Marshal(f)
				out += " " + string(b)
			}
		}
		fmt.Fprintln(p.stderr, out)
	case "eta_revised":
		rem, _ := m["remaining_p50_s"].(float64)
		basis, _ := m["basis"].(string)
		line := fmt.Sprintf("[eta] %s left (basis %s", approxDur(rem), basis)
		if f, ok := m["fraction"].(float64); ok && f > 0 {
			line += fmt.Sprintf(", %.0f%% done", 100*f)
		}
		fmt.Fprintln(p.stderr, line+")")
	default:
		fmt.Fprintln(p.stderr, summarizeEvent(typ, m))
	}
	return nil
}

// summarizeEvent renders "HH:MM:SS [type] k=v ..." from the scalar fields of an event.
func summarizeEvent(typ string, m map[string]any) string {
	var b strings.Builder
	if ts, _ := m["ts"].(string); ts != "" {
		if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			b.WriteString(t.Local().Format("15:04:05 "))
		}
	}
	if typ == "" {
		typ = "event"
	}
	fmt.Fprintf(&b, "[%s]", typ)
	keys := make([]string, 0, len(m))
	for k := range m {
		switch k {
		case "ts", "type", "seq", "run", "stats", "gpu":
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		var s string
		switch v := m[k].(type) {
		case string:
			s = v
		case float64:
			s = fmt.Sprintf("%g", v)
		case bool:
			s = fmt.Sprint(v)
		case nil:
			continue
		default:
			bs, _ := json.Marshal(v)
			s = string(bs)
		}
		if len(s) > 120 {
			s = s[:117] + "..."
		}
		if strings.ContainsAny(s, " \t") {
			s = fmt.Sprintf("%q", s)
		}
		fmt.Fprintf(&b, " %s=%s", k, s)
	}
	return b.String()
}

func isTerminal(s pb.JobStatus) bool {
	return s == pb.JobStatus_SUCCEEDED || s == pb.JobStatus_FAILED || s == pb.JobStatus_CANCELED
}

// jobExitCode maps a finished job to the submitter's process exit code (DIST.md §4).
func jobExitCode(info *pb.JobInfo) int {
	switch info.GetStatus() {
	case pb.JobStatus_SUCCEEDED:
		return 0
	case pb.JobStatus_CANCELED:
		return 130
	case pb.JobStatus_FAILED:
		switch info.GetReason() {
		case "heartbeat_timeout":
			return 125
		case "timeout":
			return 124
		case "gpu_error":
			return 70
		}
		if c := int(info.GetExitCode()) & 0xff; c != 0 {
			return c
		}
		return 1
	}
	return 1
}

func tsTime(t *timestamppb.Timestamp) (time.Time, bool) {
	if t == nil || (t.GetSeconds() == 0 && t.GetNanos() == 0) || !t.IsValid() {
		return time.Time{}, false
	}
	return t.AsTime(), true
}

// jobSummary is the one-line result printed after a wait.
func jobSummary(info *pb.JobInfo, outDir string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "job %s %s", info.GetJobId(), info.GetStatus())
	if info.GetStatus() != pb.JobStatus_CANCELED || info.GetExitCode() != 0 {
		fmt.Fprintf(&b, " exit=%d", info.GetExitCode())
	}
	if r := info.GetReason(); r != "" {
		fmt.Fprintf(&b, " reason=%s", r)
	}
	if w := info.GetWorkerName(); w != "" {
		fmt.Fprintf(&b, " worker=%s", w)
	}
	if s, ok := tsTime(info.GetStarted()); ok {
		if f, ok := tsTime(info.GetFinished()); ok {
			fmt.Fprintf(&b, " elapsed=%s", humanDuration(f.Sub(s)))
		}
	}
	if e := info.GetEta(); info.GetStatus() == pb.JobStatus_SUCCEEDED && e.GetActualActiveS() > 0 && e.GetPrior().GetKnown() {
		fmt.Fprintf(&b, " active=%s (estimated %s, p80 %s)", approxDur(e.GetActualActiveS()), approxDur(e.GetPrior().GetP50Seconds()), approxDur(e.GetPrior().GetP80Seconds()))
	}
	if n := len(info.GetOutputs()); n > 0 {
		var total uint64
		for _, o := range info.GetOutputs() {
			total += o.GetBlob().GetSize()
		}
		fmt.Fprintf(&b, " outputs=%d (%s)", n, humanSize(total))
		if outDir != "" {
			fmt.Fprintf(&b, " -> %s", outDir)
		}
	}
	if e := info.GetError(); e != "" {
		fmt.Fprintf(&b, " error=%q", e)
	}
	return b.String()
}
