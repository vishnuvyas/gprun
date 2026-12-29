package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"gpurun/internal/abi"
	"gpurun/internal/events"
	"gpurun/internal/gpu"
	"gpurun/internal/pkg"
)

// guestPackage builds one of internal/abi/testdata/* into a package.
func guestPackage(t *testing.T, dir, manifest string) *pkg.Package {
	t.Helper()
	work := t.TempDir()
	os.WriteFile(filepath.Join(work, "manifest.json"), []byte(manifest), 0o644)
	cmd := exec.Command("go", "build", "-o", filepath.Join(work, "main.wasm"), "./internal/abi/testdata/"+dir)
	cmd.Dir = "../.."
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("cannot build wasip1 guest: %v\n%s", err, out)
	}
	tarPath := filepath.Join(t.TempDir(), "p.tar")
	if err := pkg.Pack(work, tarPath); err != nil {
		t.Fatal(err)
	}
	p, err := pkg.Read(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func runRecorded(t *testing.T, p *pkg.Package, hb time.Duration, args ...string) (code int, ev []map[string]any, path string) {
	t.Helper()
	rec, err := events.Open(t.TempDir(), p.Manifest.Name)
	if err != nil {
		t.Fatal(err)
	}
	var so, se bytes.Buffer
	code, _ = func() (int, error) {
		return Run(context.Background(), p, gpu.NewFake(), Config{Rec: rec, Heartbeat: hb}, &so, &se, args)
	}()
	if err := rec.Close(); err != nil {
		t.Fatal(err)
	}
	err = events.Read(rec.Path(), func(line []byte) bool {
		var m map[string]any
		if err := json.Unmarshal(line, &m); err != nil {
			t.Fatalf("bad line %q", line)
		}
		ev = append(ev, m)
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	return code, ev, rec.Path()
}

func parseLine(t *testing.T, line []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(line, &m); err != nil {
		t.Fatalf("bad line %q", line)
	}
	return m
}

func types(ev []map[string]any) []string {
	var out []string
	for _, e := range ev {
		out = append(out, e["type"].(string))
	}
	return out
}

func find(ev []map[string]any, typ string) []map[string]any {
	var out []map[string]any
	for _, e := range ev {
		if e["type"] == typ {
			out = append(out, e)
		}
	}
	return out
}

func TestRunRecordsLifecycleAndGPUError(t *testing.T) {
	// failfast guest, case "badhandle": one GPU call fails, guest is stopped.
	p := guestPackage(t, "failfast", `{"name":"ff","entry":"main.wasm","args":["badhandle"],"limits":{"timeout_seconds":30}}`)
	code, ev, _ := runRecorded(t, p, time.Hour)
	if code != abi.ExitCodeGPUError {
		t.Fatalf("exit = %d", code)
	}
	ts := types(ev)
	if ts[0] != "run_start" || ts[len(ts)-1] != "run_end" {
		t.Fatalf("event order: %v", ts)
	}
	start, end := ev[0], ev[len(ev)-1]
	if start["package"] != "ff" || len(start["wasm_sha256"].(string)) != 64 {
		t.Errorf("run_start: %v", start)
	}
	if end["reason"] != "gpu_error" || end["exit_code"].(float64) != float64(abi.ExitCodeGPUError) {
		t.Errorf("run_end: %v", end)
	}
	ge := end["gpu_error"].(map[string]any)
	if ge["op"] != "buffer_write" || ge["errno"].(float64) != 1 {
		t.Errorf("gpu_error: %v", ge)
	}
	if end["stats"].(map[string]any)["errors"].(float64) != 1 {
		t.Errorf("stats: %v", end["stats"])
	}
}

func TestRunRecordsGuestLogsAndHeartbeats(t *testing.T) {
	// telemetry guest: 7 logs, 2 heartbeats, then a fatal bad-pointer log.
	p := guestPackage(t, "telemetry", `{"name":"tel","entry":"main.wasm","limits":{"timeout_seconds":30}}`)
	_, ev, _ := runRecorded(t, p, time.Hour)

	logs := find(ev, "guest_log")
	if len(logs) != 7 {
		t.Fatalf("guest_log events = %d, want 7 (%v)", len(logs), types(ev))
	}
	if logs[0]["msg"] != "hello" || logs[0]["level"] != "info" || logs[0]["fields"].(map[string]any)["a"].(float64) != 1 {
		t.Errorf("log0: %v", logs[0])
	}
	if logs[2]["fields_invalid"] != true || logs[6]["truncated"] != true {
		t.Errorf("flags: %v / %v", logs[2], logs[6])
	}
	// Two heartbeats were sent back to back: the second is coalesced into the run_end stats.
	if hb := find(ev, "guest_heartbeat"); len(hb) != 1 || hb[0]["step"].(float64) != 1 {
		t.Errorf("guest_heartbeat events: %v", hb)
	}
	st := ev[len(ev)-1]["stats"].(map[string]any)
	if st["last_step"].(float64) != 7 || st["guest_heartbeats"].(float64) != 2 {
		t.Errorf("stats: %v", st)
	}
}

func TestHostHeartbeatEmitted(t *testing.T) {
	// failfast guest, case "ok": finishes immediately, so use the hello-world sleeper instead.
	p := buildPackage(t, `{"name":"sleepy","entry":"main.wasm","limits":{"timeout_seconds":1}}`)
	code, ev, _ := runRecorded(t, p, 50*time.Millisecond, "sleep")
	if code != 124 {
		t.Fatalf("exit = %d, want 124", code)
	}
	hbs := find(ev, "host_heartbeat")
	if len(hbs) < 5 {
		t.Fatalf("expected several host heartbeats in 1s at 50ms, got %d: %v", len(hbs), types(ev))
	}
	if hbs[0]["timeout_remaining_ms"].(float64) <= 0 {
		t.Errorf("heartbeat: %v", hbs[0])
	}
	if end := ev[len(ev)-1]; end["reason"] != "timeout" {
		t.Errorf("run_end: %v", end)
	}
}
