package abi

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"

	"gpurun/internal/gpu"
)

type recObs struct {
	logs  []LogEntry
	beats [][2]int64
}

func (o *recObs) Log(e LogEntry)              { o.logs = append(o.logs, e) }
func (o *recObs) Heartbeat(step, total int64) { o.beats = append(o.beats, [2]int64{step, total}) }

func buildTelemetryGuest(t *testing.T) []byte {
	t.Helper()
	out := filepath.Join(t.TempDir(), "telemetry.wasm")
	cmd := exec.Command("go", "build", "-o", out, "./testdata/telemetry")
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building guest: %v\n%s", err, b)
	}
	wasm, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return wasm
}

func TestTelemetryImports(t *testing.T) {
	wasm := buildTelemetryGuest(t)

	ctx := context.Background()
	r := wazero.NewRuntime(ctx)
	defer r.Close(ctx)
	wasi_snapshot_preview1.MustInstantiate(ctx, r)
	obs := &recObs{}
	host, err := InstantiateFailFast(ctx, r, gpu.NewFake(), WithObserver(obs))
	if err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	cfg := wazero.NewModuleConfig().WithStdout(&stdout).WithStderr(&stdout).WithName("guest")
	_, runErr := r.InstantiateWithConfig(ctx, wasm, cfg)

	// The final call has a bad pointer: fail-fast must stop the guest there.
	if host.Fatal() == nil || host.Fatal().Op != "log" || host.Fatal().Errno != gpu.ErrRange {
		t.Fatalf("expected fatal log/range error, got %v (run err %v)\nstdout:\n%s", host.Fatal(), runErr, stdout.String())
	}
	if strings.Contains(stdout.String(), "badptr") {
		t.Errorf("guest continued past the bad-pointer log call:\n%s", stdout.String())
	}

	if len(obs.logs) != 7 {
		t.Fatalf("got %d logs, want 7: %+v", len(obs.logs), obs.logs)
	}
	l := obs.logs
	if l[0].Msg != "hello" || l[0].Level != LevelInfo || string(l[0].Fields) != `{"a":1,"b":"x"}` || l[0].FieldsInvalid {
		t.Errorf("log0 = %+v", l[0])
	}
	if l[1].Level != LevelWarn || l[1].Fields != nil {
		t.Errorf("log1 = %+v", l[1])
	}
	if !l[2].FieldsInvalid || string(l[2].Fields) != `"not json {"` {
		t.Errorf("invalid fields must be preserved as a JSON string: %+v (%s)", l[2], l[2].Fields)
	}
	if !l[3].FieldsInvalid { // valid JSON but not an object
		t.Errorf("array fields must be flagged invalid: %+v", l[3])
	}
	if l[4].Level != LevelDebug || l[5].Level != LevelError {
		t.Errorf("levels must clamp: %v %v", l[4].Level, l[5].Level)
	}
	if len(l[6].Msg) != MaxLogMsg || !l[6].Truncated {
		t.Errorf("big message: len=%d truncated=%v", len(l[6].Msg), l[6].Truncated)
	}
	if len(obs.beats) != 2 || obs.beats[0] != [2]int64{1, 10} || obs.beats[1] != [2]int64{7, 10} {
		t.Errorf("beats = %v", obs.beats)
	}

	st := host.Stats()
	if st.GuestHeartbeats != 2 || st.LastStep != 7 || st.LastTotal != 10 || st.LastBeatAgeMs == nil {
		t.Errorf("stats heartbeat fields: %+v", st)
	}
	if st.Ops["log"].Calls != 8 || st.Ops["heartbeat"].Calls != 2 {
		t.Errorf("op counts: %+v", st.Ops)
	}
	if st.Errors != 1 || st.InCall != "" {
		t.Errorf("errors=%d in_call=%q", st.Errors, st.InCall)
	}
}

func TestTelemetryWithoutObserver(t *testing.T) {
	wasm := buildTelemetryGuest(t)
	ctx := context.Background()
	r := wazero.NewRuntime(ctx)
	defer r.Close(ctx)
	wasi_snapshot_preview1.MustInstantiate(ctx, r)
	if err := Instantiate(ctx, r, gpu.NewFake()); err != nil { // non-fatal mode, no observer
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	cfg := wazero.NewModuleConfig().WithStdout(&stdout).WithStderr(&stdout).WithName("guest")
	if _, err := r.InstantiateWithConfig(ctx, wasm, cfg); err != nil {
		t.Fatalf("guest must run to completion: %v\n%s", err, stdout.String())
	}
	out := stdout.String()
	for _, want := range []string{"ok_fields 0", "big_msg 0", "hb1 0", "hb2 0", "badptr 2"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestHeartbeatTimestampIsMonotonic(t *testing.T) {
	wasm := buildTelemetryGuest(t)
	ctx := context.Background()
	r := wazero.NewRuntime(ctx)
	defer r.Close(ctx)
	wasi_snapshot_preview1.MustInstantiate(ctx, r)
	host, err := InstantiateFailFast(ctx, r, gpu.NewFake(), WithObserver(&recObs{}))
	if err != nil {
		t.Fatal(err)
	}
	if !host.LastHeartbeat().IsZero() {
		t.Fatal("no heartbeat yet")
	}
	cfg := wazero.NewModuleConfig().WithStdout(&bytes.Buffer{}).WithStderr(&bytes.Buffer{}).WithName("g")
	r.InstantiateWithConfig(ctx, wasm, cfg) // ends in the fatal bad-pointer log, after 2 heartbeats
	lb := host.LastHeartbeat()
	if lb.IsZero() || !strings.Contains(lb.String(), "m=") {
		t.Errorf("heartbeat time lost its monotonic reading: %v", lb)
	}
	if d := time.Since(lb); d < 0 || d > time.Minute {
		t.Errorf("heartbeat age = %v", d)
	}
}
