package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpurun/internal/gpu"
	"gpurun/internal/pb"
)

func run(args ...string) (code int, stdout, stderr string) {
	var so, se bytes.Buffer
	code = realMain(args, &so, &se)
	return code, so.String(), se.String()
}

func clearEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"GPURUN_SERVER", "GPURUN_TOKEN", "GPURUN_WORKER_TOKEN", "GPURUN_SUBMIT_TOKEN", "GPURUN_VIEW_TOKEN"} {
		t.Setenv(k, "")
	}
}

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestUsageAndHelp(t *testing.T) {
	if c, _, se := run(); c != 2 || !strings.Contains(se, "gpurun serve") {
		t.Fatalf("no args: %d %q", c, se)
	}
	for _, cmd := range []string{"serve", "client", "submit", "jobs", "workers"} {
		c, _, se := run(cmd, "-h")
		if cmd == "jobs" {
			if c != 0 && c != 2 {
				t.Errorf("%s -h: %d", cmd, c)
			}
			continue
		}
		if c != 0 || !strings.Contains(se, "usage: gpurun "+cmd) {
			t.Errorf("%s -h: code %d stderr %q", cmd, c, se)
		}
	}
	if c, so, _ := run("help"); c != 0 || !strings.Contains(so, "gpurun workers") {
		t.Fatalf("help: %d", c)
	}
}

func TestServeArgs(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	tok := writeFile(t, dir, "tok", "secret-token\n")
	data := filepath.Join(dir, "data")
	cases := []struct {
		name string
		args []string
		env  map[string]string
		code int
		msg  string
	}{
		{"no data dir", []string{"--token-file", tok}, nil, 2, "--data-dir is required"},
		{"no tokens", []string{"--data-dir", data, "--listen", "127.0.0.1:0"}, nil, 2, "no worker token"},
		{"only worker token", []string{"--data-dir", data, "--listen", "127.0.0.1:0", "--worker-token-file", tok}, nil, 2, "no submit token"},
		{"plaintext non-loopback", []string{"--data-dir", data, "--token-file", tok}, nil, 2, "refusing to serve plaintext"},
		{"plaintext explicit ip", []string{"--data-dir", data, "--token-file", tok, "--listen", "0.0.0.0:7070"}, nil, 2, "refusing to serve plaintext"},
		{"no-auth non-loopback", []string{"--data-dir", data, "--insecure-no-auth", "--listen", ":7070"}, nil, 2, "loopback"},
		{"no-auth with tokens", []string{"--data-dir", data, "--insecure-no-auth", "--listen", "127.0.0.1:0", "--token-file", tok}, nil, 2, "conflicts"},
		{"cert without key", []string{"--data-dir", data, "--token-file", tok, "--tls-cert", "c.pem"}, nil, 2, "together"},
		{"bad size", []string{"--data-dir", data, "--token-file", tok, "--max-output", "lots"}, nil, 2, ""},
		{"bad level", []string{"--data-dir", data, "--token-file", tok, "--log-level", "loud", "--listen", "127.0.0.1:0"}, nil, 2, "log-level"},
		{"extra arg", []string{"--data-dir", data, "--token-file", tok, "--listen", "127.0.0.1:0", "oops"}, nil, 2, "unexpected"},
		{"unknown flag", []string{"--bogus"}, nil, 2, ""},
		{"missing token file", []string{"--data-dir", data, "--token-file", filepath.Join(dir, "nope"), "--listen", "127.0.0.1:0"}, nil, 1, "token file"},
		{"empty token file", []string{"--data-dir", data, "--token-file", writeFile(t, dir, "empty", " \n"), "--listen", "127.0.0.1:0"}, nil, 1, "empty"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			code, _, se := run(append([]string{"serve"}, c.args...)...)
			if code != c.code || !strings.Contains(se, c.msg) {
				t.Fatalf("code %d (want %d) stderr %q (want %q)", code, c.code, se, c.msg)
			}
			if strings.Contains(se, "secret-token") || strings.Contains(se, "goroutine") {
				t.Fatalf("leaked secret or stack: %q", se)
			}
		})
	}
}

func TestServeConfig(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	tok := writeFile(t, dir, "tok", "tk\n")
	wtok := writeFile(t, dir, "wtok", "wk\n")
	var se bytes.Buffer

	o, code := parseServe([]string{"--data-dir", "D", "--listen", "127.0.0.1:0", "--token-file", tok, "--keep-weeks", "0", "--reconnect-grace", "2m", "--max-attempts", "5", "--max-output", "2GiB"}, &se)
	if o == nil {
		t.Fatalf("code %d %s", code, se.String())
	}
	c := o.cfg
	if c.WorkerToken != "tk" || c.SubmitToken != "tk" || c.DataDir != "D" || c.KeepWeeks != 0 || c.ReconnectGrace != 2*time.Minute || c.MaxAttempts != 5 || c.DefaultMaxOutputBytes != 2<<30 || c.AllowNoAuth || c.TLS != nil {
		t.Fatalf("cfg %+v", c)
	}

	o, _ = parseServe([]string{"--data-dir", "D", "--listen", "localhost:7070", "--worker-token-file", wtok, "--submit-token-file", tok}, &se)
	if o == nil || o.cfg.WorkerToken != "wk" || o.cfg.SubmitToken != "tk" || o.cfg.KeepWeeks != 12 || o.cfg.ReconnectGrace != 15*time.Minute || o.cfg.MaxAttempts != 3 {
		t.Fatalf("cfg %+v", o)
	}

	t.Setenv("GPURUN_WORKER_TOKEN", "envw")
	t.Setenv("GPURUN_SUBMIT_TOKEN", "envs")
	o, _ = parseServe([]string{"--data-dir", "D", "--listen", ":7070", "--allow-plaintext"}, &se)
	if o == nil || o.cfg.WorkerToken != "envw" || o.cfg.SubmitToken != "envs" || o.listen != ":7070" {
		t.Fatalf("env cfg %+v", o)
	}
	t.Setenv("GPURUN_WORKER_TOKEN", "")
	t.Setenv("GPURUN_SUBMIT_TOKEN", "")

	o, _ = parseServe([]string{"--data-dir", "D", "--listen", "[::1]:7070", "--insecure-no-auth"}, &se)
	if o == nil || !o.cfg.AllowNoAuth {
		t.Fatalf("no-auth cfg %+v", o)
	}
}

func TestClientSlotArgs(t *testing.T) {
	clearEnv(t)
	var se bytes.Buffer
	o, code := parseClient([]string{"--server", "h:1", "--insecure", "--cpu-slots", "6", "--reserve-cores", "2", "--gpu-slots", "0,2"}, &se)
	if o == nil || o.cfg.CPUSlots != 6 || o.cfg.ReserveCores != 2 || o.cfg.GPUSlots != "0,2" {
		t.Fatalf("slots cfg %+v (%d) %s", o, code, se.String())
	}
	// auto spellings, and --no-gpu next to the default selection
	o, _ = parseClient([]string{"--server", "h:1", "--insecure", "--cpu-slots", "AUTO", "--gpu-slots", "none", "--no-gpu"}, &se)
	if o == nil || o.cfg.CPUSlots != 0 || !o.cfg.NoGPU {
		t.Fatalf("auto cfg %+v", o)
	}
	// --max-jobs still works, as a deprecated alias that says so
	se.Reset()
	o, _ = parseClient([]string{"--server", "h:1", "--insecure", "--max-jobs", "3"}, &se)
	if o == nil || o.cfg.MaxJobs != 3 || o.cfg.CPUSlots != 0 || !strings.Contains(se.String(), "deprecated") {
		t.Fatalf("max-jobs cfg %+v stderr %q", o, se.String())
	}
	if _, _, e := run("client", "-h"); !strings.Contains(e, "--cpu-slots") || !strings.Contains(e, "--reserve-cores") || !strings.Contains(e, "--gpu-slots") ||
		!strings.Contains(e, "deprecated alias") || !strings.Contains(e, "not") {
		t.Errorf("client -h does not document slots:\n%s", e)
	}
}

func TestClientArgs(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	tok := writeFile(t, dir, "tok", "wtok\n")
	var se bytes.Buffer
	o, code := parseClient([]string{"--server", "h:7070", "--token-file", tok, "--insecure", "--name", "box", "--work-dir", "/w", "--max-jobs", "2",
		"--label", "gpu=m4", "--label", "zone=a", "--cache-size", "512MiB", "--finish-jobs", "--no-gpu", "--allow-sleep"}, &se)
	if o == nil {
		t.Fatalf("code %d %s", code, se.String())
	}
	c := o.cfg
	if c.ServerAddr != "h:7070" || c.Token != "wtok" || !c.Insecure || c.Name != "box" || c.WorkDir != "/w" || c.MaxJobs != 2 ||
		c.Labels["gpu"] != "m4" || c.Labels["zone"] != "a" || c.CacheBytes != 512<<20 || !c.FinishJobs || !c.NoGPU || !o.allowSleep || c.Version != version || c.GPUs == nil || c.CPUSlots != 0 || c.GPUSlots != "auto" {
		t.Fatalf("cfg %+v", c)
	}
	// defaults from env
	t.Setenv("GPURUN_SERVER", "env:1")
	t.Setenv("GPURUN_TOKEN", "envtok")
	o, code = parseClient([]string{"--insecure"}, &se)
	if o == nil || o.cfg.ServerAddr != "env:1" || o.cfg.Token != "envtok" || o.cfg.CacheBytes != 20<<30 || o.cfg.MaxJobs != 0 || o.cfg.CPUSlots != 0 || o.cfg.ReserveCores != 0 {
		t.Fatalf("env cfg %+v (%d)", o, code)
	}
	t.Setenv("GPURUN_SERVER", "")
	for name, args := range map[string][]string{
		"no server":       {"--insecure"},
		"bad label":       {"--server", "h:1", "--label", "novalue"},
		"bad size":        {"--server", "h:1", "--cache-size", "20 parsecs"},
		"max jobs":        {"--server", "h:1", "--max-jobs", "-1"},
		"zero cpu slots":  {"--server", "h:1", "--cpu-slots", "0"},
		"junk cpu slots":  {"--server", "h:1", "--cpu-slots", "many"},
		"huge cpu slots":  {"--server", "h:1", "--cpu-slots", "5000"},
		"both":            {"--server", "h:1", "--cpu-slots", "2", "--max-jobs", "2"},
		"neg reserve":     {"--server", "h:1", "--reserve-cores", "-1"},
		"junk gpu slots":  {"--server", "h:1", "--gpu-slots", "x"},
		"dup gpu slots":   {"--server", "h:1", "--gpu-slots", "1,1"},
		"no-gpu vs slots": {"--server", "h:1", "--no-gpu", "--gpu-slots", "0"},
		"extra arg":       {"--server", "h:1", "extra"},
		"bad level":       {"--server", "h:1", "--log-level", "x"},
		"unknown":         {"--bogus"},
		"missing tok":     {"--server", "h:1", "--insecure", "--token-file", filepath.Join(dir, "nope")},
	} {
		se.Reset()
		o, code := parseClient(args, &se)
		want := 2
		if name == "missing tok" {
			want = 1
		}
		if o != nil || code != want {
			t.Errorf("%s: o=%v code=%d (want %d) %s", name, o, code, want, se.String())
		}
	}
}

func TestSubmitArgs(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	f := writeFile(t, dir, "a.txt", "a")
	var se bytes.Buffer

	o, code := parseSubmit([]string{"--server", "h:1", "pkg.tar", "--input", "data/a.txt=" + f, "--param", "k=v=w", "--param", "z=", "--name", "nm", "--label", "l=1",
		"--require-gpu", "--worker", "w1", "--timeout", "90m", "--heartbeat-timeout", "45", "--max-output", "1GiB", "--follow", "--out", "O", "--input-dir", dir,
		"--", "--flag", "x"}, &se)
	if o == nil {
		t.Fatalf("code %d %s", code, se.String())
	}
	if o.pkgPath != "pkg.tar" || len(o.inputs) != 1 || o.inputs[0].Guest != "data/a.txt" || o.params["k"] != "v=w" || o.params["z"] != "" ||
		o.name != "nm" || o.labels["l"] != "1" || !o.requireGPU || o.worker != "w1" || o.timeout.secs != 5400 || o.hbTimeout.secs != 45 ||
		o.maxOut.n != 1<<30 || !o.wait || o.out != "O" || len(o.inputDirs) != 1 || strings.Join(o.guestArgs, " ") != "--flag x" || o.conn.server != "h:1" {
		t.Fatalf("opts %+v", o)
	}

	// flags before the package and env server
	t.Setenv("GPURUN_SERVER", "env:9")
	o, _ = parseSubmit([]string{"--wait", "p.tar"}, &se)
	if o == nil || o.conn.server != "env:9" || !o.wait {
		t.Fatalf("opts %+v", o)
	}
	t.Setenv("GPURUN_SERVER", "")

	for name, args := range map[string][]string{
		"no package":       {"--server", "h:1"},
		"two packages":     {"--server", "h:1", "a.tar", "b.tar"},
		"no server":        {"a.tar"},
		"out without wait": {"--server", "h:1", "a.tar", "--out", "x"},
		"bad input":        {"--server", "h:1", "a.tar", "--input", "nofile"},
		"dotdot input":     {"--server", "h:1", "a.tar", "--input", "../x=" + f},
		"abs input":        {"--server", "h:1", "a.tar", "--input", "/x=" + f},
		"bad param":        {"--server", "h:1", "a.tar", "--param", "novalue"},
		"bad timeout":      {"--server", "h:1", "a.tar", "--timeout", "soon"},
		"bad size":         {"--server", "h:1", "a.tar", "--max-output", "x"},
		"unknown flag":     {"--server", "h:1", "a.tar", "--bogus"},
	} {
		se.Reset()
		if o, code := parseSubmit(args, &se); o != nil || code != 2 {
			t.Errorf("%s: o=%v code=%d %s", name, o, code, se.String())
		}
	}
	// missing package file is a runtime error (1), before any network
	if c, _, se := run("submit", "--server", "127.0.0.1:1", "--insecure", filepath.Join(dir, "missing.tar")); c != 1 || strings.Contains(se, "goroutine") {
		t.Fatalf("missing pkg: %d %q", c, se)
	}
}

func TestExpandInputs(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "d/a.txt", "a")
	writeFile(t, dir, "d/sub/b.txt", "b")
	outside := writeFile(t, dir, "outside.txt", "x")
	if err := os.Symlink(outside, filepath.Join(dir, "d", "link.txt")); err != nil {
		t.Skip("no symlinks")
	}
	os.Symlink(filepath.Join(dir, "d"), filepath.Join(dir, "d", "loop"))

	o := &submitOpts{inputDirs: []string{filepath.Join(dir, "d")}, inputs: []inputSpec{{Guest: "extra/c.txt", Local: outside}}}
	got, skipped, err := expandInputs(o)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, in := range got {
		names = append(names, in.Guest)
	}
	if strings.Join(names, ",") != "a.txt,extra/c.txt,sub/b.txt" || skipped != 2 {
		t.Fatalf("names %v skipped %d", names, skipped)
	}
	for name, o := range map[string]*submitOpts{
		"dup":      {inputs: []inputSpec{{Guest: "a", Local: outside}, {Guest: "a", Local: outside}}},
		"missing":  {inputs: []inputSpec{{Guest: "a", Local: filepath.Join(dir, "none")}}},
		"dir file": {inputs: []inputSpec{{Guest: "a", Local: dir}}},
		"clash":    {inputs: []inputSpec{{Guest: "a", Local: outside}, {Guest: "a/b", Local: outside}}},
		"bad dir":  {inputDirs: []string{filepath.Join(dir, "none")}},
		"dir dup":  {inputDirs: []string{filepath.Join(dir, "d")}, inputs: []inputSpec{{Guest: "a.txt", Local: outside}}},
	} {
		if _, _, err := expandInputs(o); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestJobsAndWorkersArgs(t *testing.T) {
	clearEnv(t)
	for name, args := range map[string][]string{
		"jobs bare":         {"jobs"},
		"jobs unknown":      {"jobs", "--server", "h:1", "frobnicate"},
		"get no id":         {"jobs", "--server", "h:1", "get"},
		"get two ids":       {"jobs", "--server", "h:1", "get", "a", "b"},
		"cancel no id":      {"jobs", "--server", "h:1", "cancel"},
		"watch no id":       {"jobs", "--server", "h:1", "watch"},
		"fetch no id":       {"jobs", "--server", "h:1", "fetch", "--out", "x"},
		"list bad status":   {"jobs", "--server", "h:1", "list", "--status", "sleeping"},
		"list extra":        {"jobs", "--server", "h:1", "list", "x"},
		"list no server":    {"jobs", "list"},
		"get no server":     {"jobs", "get", "j1"},
		"workers no server": {"workers"},
		"workers extra":     {"workers", "--server", "h:1", "x"},
		"workers unknown":   {"workers", "--bogus"},
	} {
		if c, _, se := run(args...); c != 2 || strings.Contains(se, "goroutine") || se == "" {
			t.Errorf("%s: code %d stderr %q", name, c, se)
		}
	}
	// flags after the subcommand are accepted too (reaches the dial, which does not connect: unreachable -> 1)
	c, _, se := run("jobs", "get", "j1", "--server", "127.0.0.1:1", "--insecure")
	if c != 1 || !strings.Contains(se, "cannot reach server") {
		t.Fatalf("unreachable: %d %q", c, se)
	}
	if sts, err := parseStatuses("queued, Running"); err != nil || len(sts) != 2 || sts[0] != pb.JobStatus_QUEUED || sts[1] != pb.JobStatus_RUNNING {
		t.Fatalf("statuses %v %v", sts, err)
	}
}

func TestRunFlagsErrors(t *testing.T) {
	if c, _, _ := run("run", "--param", "bad", "x.tar"); c != 2 {
		t.Fatalf("bad param: %d", c)
	}
	if c, _, se := run("run", "--in", t.TempDir(), "/nonexistent.tar"); c != 1 || strings.Contains(se, "goroutine") {
		t.Fatalf("missing pkg: %d %q", c, se)
	}
}

func TestRunLocalInOutParam(t *testing.T) {
	tar := guestPackage(t)
	old := newDevice
	newDevice = func() (gpu.Device, error) { return gpu.NewFake(), nil }
	defer func() { newDevice = old }()

	dir := t.TempDir()
	in := filepath.Join(dir, "in")
	writeFile(t, in, "greeting.txt", "hello in")
	writeFile(t, in, "nested/x.bin", "x")
	out := filepath.Join(dir, "out", "deeper") // created if missing
	code, so, se := run("run", "--no-log", "--allow-sleep", "--in", in, "--out", out, "--param", "who=bob", "--param", "n=1", tar, "--", "arg1")
	if code != 0 {
		t.Fatalf("code %d\nstdout %s\nstderr %s", code, so, se)
	}
	if !strings.Contains(so, "hello from guest") || !strings.Contains(so, "arg1") {
		t.Fatalf("stdout %q", so)
	}
	if got, _ := os.ReadFile(filepath.Join(out, "result.txt")); string(got) != "HELLO IN|bob|local" {
		t.Fatalf("result.txt=%q", got)
	}
	// NOTE: vfs.Prepare derives /job/spec.json "inputs" from Spec.Inputs only, so in local
	// mode it is empty even when --in has files (reported to the lead); only check it exists.
	if _, err := os.Stat(filepath.Join(out, "sub", "inputs.txt")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(se, "outputs: "+out) {
		t.Fatalf("stderr should say where outputs are: %q", se)
	}
	// --in is untouched and nothing was written into it
	if ents, _ := os.ReadDir(in); len(ents) != 2 {
		t.Fatalf("in dir changed: %v", ents)
	}

	// defaults: empty /in, temporary /out
	before, _ := filepath.Glob(filepath.Join(os.TempDir(), "gpurun-run-*"))
	code, so, se = run("run", "--no-log", "--allow-sleep", tar)
	if code != 0 || !strings.Contains(so, "hello from guest") {
		t.Fatalf("default run: %d %q %q", code, so, se)
	}
	after, _ := filepath.Glob(filepath.Join(os.TempDir(), "gpurun-run-*"))
	if len(after) > len(before) {
		t.Fatalf("scratch dir leaked: %v -> %v", before, after)
	}

	// guest failure exit code passes through, outputs still kept
	out2 := filepath.Join(dir, "out2")
	code, _, _ = run("run", "--no-log", "--allow-sleep", "--out", out2, tar, "--", "fail")
	if code != 3 {
		t.Fatalf("fail mode: %d", code)
	}
	if _, err := os.Stat(filepath.Join(out2, "partial.txt")); err != nil {
		t.Fatal(err)
	}
	// --in must be a directory
	if c, _, se := run("run", "--no-log", "--in", filepath.Join(in, "greeting.txt"), tar); c != 1 || !strings.Contains(se, "not a directory") {
		t.Fatalf("in file: %d %q", c, se)
	}
}

func TestHelpers(t *testing.T) {
	for in, want := range map[string]uint64{"0": 0, "123": 123, "20GiB": 20 << 30, "512MiB": 512 << 20, "4GB": 4e9, "1.5g": 3 << 29, "10 kib": 10 << 10, "7B": 7} {
		if got, err := parseSize(in); err != nil || got != want {
			t.Errorf("parseSize(%q)=%d,%v want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "GiB", "-1", "1XB", "abc", "1e400"} {
		if _, err := parseSize(in); err == nil {
			t.Errorf("parseSize(%q) accepted", in)
		}
	}
	var s secondsFlag
	for in, want := range map[string]uint32{"60": 60, "2m": 120, "1h30m": 5400, "0": 0} {
		if err := s.Set(in); err != nil || s.secs != want {
			t.Errorf("seconds %q -> %d %v", in, s.secs, err)
		}
	}
	if s.Set("-5") == nil || s.Set("x") == nil {
		t.Error("bad seconds accepted")
	}
	if humanSize(1536) != "1.5 KiB" || humanSize(5) != "5 B" || humanSize(3<<30) != "3.0 GiB" {
		t.Errorf("humanSize: %s %s %s", humanSize(1536), humanSize(5), humanSize(3<<30))
	}
	if humanDuration(90*time.Second) != "1m30s" || humanDuration(2*time.Hour+5*time.Minute) != "2h05m" || humanDuration(500*time.Millisecond) != "500ms" {
		t.Error("humanDuration")
	}
}

func TestJobExitCode(t *testing.T) {
	cases := []struct {
		info *pb.JobInfo
		want int
	}{
		{&pb.JobInfo{Status: pb.JobStatus_SUCCEEDED}, 0},
		{&pb.JobInfo{Status: pb.JobStatus_CANCELED, Reason: "canceled"}, 130},
		{&pb.JobInfo{Status: pb.JobStatus_FAILED, ExitCode: 3, Reason: "guest_exit"}, 3},
		{&pb.JobInfo{Status: pb.JobStatus_FAILED, ExitCode: 0, Reason: "worker_lost"}, 1},
		{&pb.JobInfo{Status: pb.JobStatus_FAILED, ExitCode: 1, Reason: "heartbeat_timeout"}, 125},
		{&pb.JobInfo{Status: pb.JobStatus_FAILED, ExitCode: 1, Reason: "timeout"}, 124},
		{&pb.JobInfo{Status: pb.JobStatus_FAILED, ExitCode: 1, Reason: "gpu_error"}, 70},
		{&pb.JobInfo{Status: pb.JobStatus_FAILED, ExitCode: 256, Reason: "guest_exit"}, 1},
		{&pb.JobInfo{Status: pb.JobStatus_RUNNING}, 1},
	}
	for _, c := range cases {
		if got := jobExitCode(c.info); got != c.want {
			t.Errorf("%v %s: %d want %d", c.info.Status, c.info.Reason, got, c.want)
		}
	}
}

func TestEventPrinter(t *testing.T) {
	var so, se bytes.Buffer
	p := &eventPrinter{&so, &se}
	ev := func(m map[string]any) *pb.JobEvent {
		b, _ := json.Marshal(m)
		return &pb.JobEvent{Seq: 1, Json: b}
	}
	p.print(ev(map[string]any{"type": "guest_output", "stream": "stdout", "line": "hello"}))
	p.print(ev(map[string]any{"type": "guest_output", "stream": "stderr", "line": "oops"}))
	p.print(ev(map[string]any{"type": "guest_output", "stream": "stdout", "line": "part", "partial": true}))
	p.print(ev(map[string]any{"type": "guest_log", "level": "info", "msg": "step done", "fields": map[string]any{"n": 3}}))
	p.print(ev(map[string]any{"type": "guest_log", "level": "warn", "msg": "bare", "fields": map[string]any{}}))
	p.print(ev(map[string]any{"type": "host_heartbeat", "elapsed_ms": 5}))
	p.print(ev(map[string]any{"type": "job_state", "status": "RUNNING", "worker": "w 1", "ts": "2026-01-02T03:04:05Z"}))
	p.print(&pb.JobEvent{Seq: 9, Json: []byte("not json")})
	if so.String() != "hello\npart" {
		t.Errorf("stdout %q", so.String())
	}
	lines := strings.Split(strings.TrimSpace(se.String()), "\n")
	if len(lines) != 5 || lines[0] != "oops" || lines[1] != `[info] step done {"n":3}` || lines[2] != "[warn] bare" ||
		!strings.Contains(lines[3], "[job_state] status=RUNNING worker=\"w 1\"") || !strings.Contains(lines[4], "[event 9]") {
		t.Errorf("stderr %q", lines)
	}
	if strings.Contains(se.String(), "host_heartbeat") {
		t.Error("host_heartbeat should be quiet")
	}
}

func TestTables(t *testing.T) {
	now := time.Now()
	ts := func(d time.Duration) *pb.JobInfo { return nil }
	_ = ts
	var b bytes.Buffer
	printJobTable(&b, nil, now)
	if !strings.Contains(b.String(), "no jobs") {
		t.Fatal(b.String())
	}
	b.Reset()
	printJobTable(&b, []*pb.JobInfo{
		{JobId: "j-1", Spec: &pb.JobSpec{Name: "alpha"}, Status: pb.JobStatus_QUEUED, QueuePosition: 2},
		{JobId: "j-2", Spec: &pb.JobSpec{Name: "beta"}, Status: pb.JobStatus_FAILED, ExitCode: 3, Reason: "guest_exit", WorkerName: "w1"},
	}, now)
	out := b.String()
	for _, want := range []string{"ID", "STATUS", "QUEUED #2", "FAILED", "3 (guest_exit)", "w1"} {
		if !strings.Contains(out, want) {
			t.Errorf("table missing %q:\n%s", want, out)
		}
	}
	b.Reset()
	printWorkerTable(&b, []*pb.WorkerInfo{{WorkerId: "abcdef0123456789", Name: "m4", Connected: true,
		Caps: &pb.Capabilities{Gpu: &pb.GPUInfo{Name: "Apple M4"}, Total: &pb.Resources{CpuCores: 10, MemoryBytes: 16 << 30}, Available: &pb.Resources{MemoryBytes: 8 << 30}, MaxConcurrentJobs: 1, Labels: map[string]string{"a": "b"}}}}, now)
	for _, want := range []string{"m4", "abcdef01", "connected", "Apple M4", "16.0 GiB", "CPU SLOTS", "GPU SLOTS", "0/1", "a=b"} { // old server: max_concurrent_jobs fallback
		if !strings.Contains(b.String(), want) {
			t.Errorf("workers table missing %q:\n%s", want, b.String())
		}
	}
	// slot-aware: 3 of 8 cpu slots and 1 of 2 gpu slots in use
	b.Reset()
	printWorkerTable(&b, []*pb.WorkerInfo{{WorkerId: "w2", Name: "big", Connected: true,
		CpuSlotsTotal: 8, CpuSlotsFree: 5, GpuSlotsTotal: 2, GpuSlotsFree: 1, RunningJobIds: []string{"a", "b"},
		Caps: &pb.Capabilities{Gpu: &pb.GPUInfo{Name: "GPU A"}, GpuSlots: []*pb.GPUSlot{{Index: 0}, {Index: 1}}, CpuSlots: 8, Total: &pb.Resources{CpuCores: 8}}}}, now)
	for _, want := range []string{"3/8", "1/2", "GPU A (+1)"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("slot-aware workers table missing %q:\n%s", want, b.String())
		}
	}
	b.Reset()
	printJobDetail(&b, &pb.JobInfo{JobId: "j-8", Status: pb.JobStatus_RUNNING, WorkerName: "big",
		Slots: &pb.SlotAssignment{CpuSlots: []uint32{2, 3}, GpuIndex: ptr(uint32(1))},
		Spec:  &pb.JobSpec{Requirements: &pb.Requirements{Gpu: true, CpuSlots: 2}, Package: &pb.BlobRef{Digest: "sha256:" + strings.Repeat("a", 64)}}})
	for _, want := range []string{"slots:", "cpu 2,3; gpu 1", "cpu-slots=2"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("job detail missing %q:\n%s", want, b.String())
		}
	}
	b.Reset()
	printJobDetail(&b, &pb.JobInfo{JobId: "j-9", Status: pb.JobStatus_SUCCEEDED, Reason: "ok", Spec: &pb.JobSpec{Name: "n", Package: &pb.BlobRef{Digest: "sha256:" + strings.Repeat("a", 64), Size: 10}},
		Outputs: []*pb.OutputFile{{Path: "r.txt", Blob: &pb.BlobRef{Size: 2048}}}})
	if !strings.Contains(b.String(), "r.txt (2.0 KiB)") || !strings.Contains(b.String(), "SUCCEEDED") {
		t.Errorf("detail:\n%s", b.String())
	}
}

func ptr[T any](v T) *T { return &v }
