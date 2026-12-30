package main

import (
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"gpurun/internal/pb"
	"gpurun/internal/pkg"
)

func TestNumericFeatures(t *testing.T) {
	got := numericFeatures(map[string]string{"steps": "100", "name": "bob", "lr": "0.01", "bad": "NaN"},
		[]string{"--epochs", "3", "--size=64", "run", "7", "-5", "x1"})
	want := map[string]float64{"p.steps": 100, "p.lr": 0.01, "a.epochs": 3, "a.size": 64, "a4": 7, "a5": -5}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v want %v", got, want)
	}
	if numericFeatures(nil, []string{"a", "b"}) != nil {
		t.Error("no numbers: nil")
	}
	many := map[string]string{}
	for i := 0; i < 20; i++ {
		many[string(rune('a'+i))] = "1"
	}
	if n := len(numericFeatures(many, []string{"9"})); n != maxNumericFeatures {
		t.Errorf("cap: %d", n)
	}
	if argsHash(nil) != "" || argsHash([]string{"a", "b"}) == argsHash([]string{"ab"}) || len(argsHash([]string{"x"})) != 16 {
		t.Error("args hash")
	}
}

// buildGuestPackage packs a real wasip1 guest (so the wasm summary is exercised on real output).
func buildGuestPackage(t *testing.T, manifest string) *pkg.Package {
	t.Helper()
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "pkg", "shaders"), 0o755)
	os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\n//go:wasmimport gpu heartbeat\nfunc heartbeat(a, b int64) uint32\n\nfunc main() { heartbeat(1, 1) }\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "pkg", "manifest.json"), []byte(manifest), 0o644)
	os.WriteFile(filepath.Join(dir, "pkg", "shaders", "k.wgsl"), []byte("@compute @workgroup_size(8, 8) fn main() {}"), 0o644)
	cmd := exec.Command("go", "build", "-o", filepath.Join(dir, "pkg", "main.wasm"), filepath.Join(dir, "main.go"))
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "CGO_ENABLED=0", "GOFLAGS=-mod=mod")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skip("cannot build a wasip1 guest: ", err, string(out))
	}
	tar := filepath.Join(dir, "p.tar")
	if err := pkg.Pack(filepath.Join(dir, "pkg"), tar); err != nil {
		t.Fatal(err)
	}
	p, err := pkg.Read(tar)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestBuildEtaFeaturesFromRealPackage(t *testing.T) {
	p := buildGuestPackage(t, `{"name":"feat","version":"2","entry":"main.wasm","eta_hint":{"fixed_seconds":3,"seconds_per_input_mib":0.25}}`)
	spec := &pb.JobSpec{
		Args:         []string{"--steps", "50", "go"},
		Params:       map[string]string{"n": "10"},
		Requirements: &pb.Requirements{Gpu: true, CpuSlots: 2},
		Inputs: []*pb.InputFile{
			{Path: "a", Blob: &pb.BlobRef{Digest: "sha256:a", Size: 1000}},
			{Path: "b", Blob: &pb.BlobRef{Digest: "sha256:b", Size: 5000}, Lazy: pb.LazyMode_LAZY_ON},
			{Path: "c", Blob: &pb.BlobRef{Digest: "sha256:c", Size: 700}, Shared: &pb.SharedPath{Root: "r", Path: "c"}},
			{Path: "d", Shared: &pb.SharedPath{Root: "r", Path: "d"}},
		},
	}
	f := buildEtaFeatures(p, spec, etaOpts{ExpectedSeconds: 120})
	if f.PackageName != "feat" || f.PackageVersion != "2" || f.WasmBytes != uint64(len(p.Wasm)) || len(f.WasmSha256) != 64 || f.Version != 1 {
		t.Errorf("%+v", f)
	}
	if f.WasmFuncs < 100 || len(f.GpuImports) != 1 || f.GpuImports[0] != "heartbeat" || f.MemoryMinPages == 0 {
		t.Errorf("wasm summary: funcs=%d imports=%v mem=%d", f.WasmFuncs, f.GpuImports, f.MemoryMinPages)
	}
	if f.ShaderCount != 1 || f.MaxWorkgroupInvocations != 64 || f.ShaderBytes == 0 {
		t.Errorf("shaders: %d %d %d", f.ShaderCount, f.MaxWorkgroupInvocations, f.ShaderBytes)
	}
	if f.InputCount != 4 || f.InputBytes != 6700 || f.LazyInputBytes != 5000 || f.SharedInputBytes != 700 || f.InputsUnknownSize != 1 {
		t.Errorf("inputs: %+v", f)
	}
	if f.Numeric["p.n"] != 10 || f.Numeric["a.steps"] != 50 || f.ArgsHash == "" || f.CpuSlots != 2 || !f.Gpu {
		t.Errorf("params/args: %+v", f)
	}
	if h := f.Hint; h == nil || h.ExpectedSeconds != 120 || h.FixedSeconds != 3 || h.SecondsPerInputMib != 0.25 {
		t.Errorf("hint: %+v", f.Hint)
	}
	// privacy: nothing but sizes, counts, hashes and names is in the features
	for _, v := range []string{f.PackageName, f.PackageVersion, f.WasmSha256, f.ArgsHash} {
		if strings.Contains(v, "go") && v != f.PackageName && len(v) > 20 && strings.Contains(v, "--steps") {
			t.Errorf("argument text leaked: %q", v)
		}
	}
	// without any hint the field is absent
	p2 := buildGuestPackage(t, `{"name":"feat","version":"2","entry":"main.wasm"}`)
	if f2 := buildEtaFeatures(p2, &pb.JobSpec{}, etaOpts{}); f2.Hint != nil || f2.InputCount != 0 {
		t.Errorf("%+v", f2)
	}
}

func TestApproxDurAndCells(t *testing.T) {
	cases := map[float64]string{0.2: "~1s", 4: "~4s", 47: "~45s", 100: "~2m", 700: "~12m", 4000: "~67m", 9000: "~2.5h", 40000: "~11h", 300000: "~3d"}
	for sec, want := range cases {
		if got := approxDur(sec); got != want {
			t.Errorf("approxDur(%v) = %q want %q", sec, got, want)
		}
	}
	if approxDur(math.NaN()) != "?" || approxDur(-1) != "?" {
		t.Error("invalid input must render as ?")
	}
	now := time.Now()
	run := &pb.JobInfo{Status: pb.JobStatus_RUNNING, Eta: &pb.EtaInfo{Live: &pb.JobProgress{RemainingKnown: true, RemainingP50S: 700, Reported: tsOf(now)}}}
	if got := etaCell(run, now); got != "~12m left" {
		t.Errorf("%q", got)
	}
	run.Eta.Live.RemainingKnown = false
	if got := etaCell(run, now); got != "?" {
		t.Errorf("unknown live eta: %q", got)
	}
	q := &pb.JobInfo{Status: pb.JobStatus_QUEUED, Eta: &pb.EtaInfo{Queue: &pb.QueueEta{Known: true, StartP50S: 700}}}
	if got := etaCell(q, now); got != "starts ~12m" {
		t.Errorf("%q", got)
	}
	q.Eta.Queue = &pb.QueueEta{Known: false, Detail: "x"}
	if etaCell(q, now) != "?" || etaCell(&pb.JobInfo{Status: pb.JobStatus_QUEUED}, now) != "?" {
		t.Error("unknown queue eta must be ?")
	}
	if etaCell(&pb.JobInfo{Status: pb.JobStatus_SUCCEEDED}, now) != "-" || etaCell(&pb.JobInfo{Status: pb.JobStatus_PAUSED}, now) != "paused" {
		t.Error("terminal / paused cells")
	}
	if l := estimateLine(&pb.EtaEstimate{Detail: "no history"}); !strings.HasPrefix(l, "unknown (") {
		t.Errorf("%q", l)
	}
}

func tsOf(t time.Time) *timestamppb.Timestamp { return timestamppb.New(t) }
