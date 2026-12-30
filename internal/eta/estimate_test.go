package eta

import (
	"math"
	"testing"
)

func powerHist(pkg string, n int, a, b float64) []Sample {
	var h []Sample
	for i := 0; i < n; i++ {
		bytes := float64(int64(1<<20) << uint(i%8))
		h = append(h, Sample{Package: pkg, WasmSHA: "w1", InputBytes: bytes, Seconds: a * math.Pow(bytes, b)})
	}
	return h
}

func TestPredictOrderOfPreference(t *testing.T) {
	f := Features{Package: "p", InputBytes: 64 << 20}
	// nothing at all, no input size: unknown, and it says why
	if e := Predict(Features{Package: "p"}, "", nil, nil); e.Known || e.Basis != BasisNone || e.Detail == "" || e.P50 != 0 {
		t.Errorf("want unknown: %+v", e)
	}
	// no history, input size: low-confidence heuristic with a wide interval
	e := Predict(f, "", nil, nil)
	if !e.Known || e.Basis != BasisHeuristic || e.Confidence != ConfLow || e.P80 < 3*e.P50 {
		t.Errorf("heuristic: %+v", e)
	}
	if g := Predict(Features{Package: "p", InputBytes: 64 << 20, UsesGPU: true}, "", nil, nil); g.P50 <= 0 || g.Detail == e.Detail {
		t.Errorf("a gpu guest should be assumed faster than a cpu one: %v vs %v", g.P50, e.P50)
	}
	// a hint beats the heuristic
	f.Hint = &Hint{ExpectedSeconds: 600}
	e = Predict(f, "", nil, nil)
	if e.Basis != BasisHint || e.P50 != 600 || e.P80 != 900 || e.Confidence != ConfLow {
		t.Errorf("hint: %+v", e)
	}
	f.Hint = &Hint{FixedSeconds: 10, SecondsPerMiB: 0.5}
	if e = Predict(f, "", nil, nil); e.Basis != BasisHint || math.Abs(e.P50-42) > 1e-9 {
		t.Errorf("manifest hint: %+v", e)
	}
	// one or two earlier runs beat the heuristic but not a hint; they are wide and unscaled
	one := []Sample{{Package: "p", InputBytes: 1 << 20, Seconds: 100}}
	f.Hint = nil
	e = Predict(f, "", one, nil)
	if e.Basis != BasisHistorySame || e.N != 1 || e.Confidence != ConfLow || math.Abs(e.P50-100) > 1e-6 || e.P80 < 200 {
		t.Errorf("one run: %+v", e)
	}
	f.Hint = &Hint{ExpectedSeconds: 7}
	if e = Predict(f, "", one, nil); e.Basis != BasisHint {
		t.Errorf("hint should outrank a single earlier run: %+v", e)
	}
	// three or more runs: regression wins over the hint
	e = Predict(f, "", powerHist("p", 6, 1e-6, 1.0), nil)
	if e.Basis != BasisHistoryRegression {
		t.Errorf("regression: %+v", e)
	}
	// history of another package is ignored
	if e = Predict(Features{Package: "other", InputBytes: 5 << 20}, "", powerHist("p", 20, 1e-6, 1), nil); e.Basis != BasisHeuristic {
		t.Errorf("foreign history used: %+v", e)
	}
}

func TestPredictExactRecovery(t *testing.T) {
	// noiseless power law: the fit must recover it (to the ridge's tiny shrinkage) with a tight interval
	h := powerHist("p", 8, 2e-7, 0.9)
	f := Features{Package: "p", InputBytes: 37 << 20}
	e := Predict(f, "", h, nil)
	want := 2e-7 * math.Pow(f.InputBytes, 0.9)
	if math.Abs(e.P50/want-1) > 0.02 {
		t.Errorf("p50 %v want %v", e.P50, want)
	}
	if e.P80/e.P50 > 1.1 {
		t.Errorf("interval too wide for noiseless data: %+v", e)
	}
	if e.P80 <= e.P50 {
		t.Error("p80 must exceed p50")
	}
	if e.P80/e.P50 < math.Exp(0.8*sigmaFloor) {
		t.Error("interval narrower than the precision floor")
	}
}

func TestPredictMedianWhenNothingVaries(t *testing.T) {
	var h []Sample
	for _, s := range []float64{10, 11, 9.5, 10.5, 10.2} {
		h = append(h, Sample{Package: "p", InputBytes: 1 << 20, Seconds: s})
	}
	e := Predict(Features{Package: "p", InputBytes: 1 << 20}, "", h, nil)
	if e.Basis != BasisHistorySame || math.Abs(e.P50-10.2) > 0.1 || e.N != 5 {
		t.Errorf("%+v", e)
	}
}

func TestPredictPrefersSameWasmBuild(t *testing.T) {
	old := powerHist("p", 10, 1e-5, 1.0) // wasm "w1": 10x slower
	for i := range old {
		old[i].WasmSHA = "w1"
	}
	fresh := powerHist("p", 6, 1e-6, 1.0)
	for i := range fresh {
		fresh[i].WasmSHA = "w2"
	}
	f := Features{Package: "p", WasmSHA: "w2", InputBytes: 32 << 20}
	e := Predict(f, "", append(old, fresh...), nil)
	want := 1e-6 * f.InputBytes
	if math.Abs(e.P50/want-1) > 0.05 || e.N != 6 {
		t.Errorf("should model only the matching build: %+v (want ~%v)", e, want)
	}
	// without enough runs of the build, the others are used and the detail admits it
	e = Predict(Features{Package: "p", WasmSHA: "w3", InputBytes: 32 << 20}, "", append(old, fresh...), nil)
	if e.N != 16 || !contains(e.Detail, "other builds") {
		t.Errorf("%+v", e)
	}
}

func TestPredictExtrapolationLowersConfidence(t *testing.T) {
	h := powerHist("p", 24, 2e-7, 0.9) // 1 MiB .. 128 MiB
	in := Predict(Features{Package: "p", InputBytes: 50 << 20}, "", h, nil)
	out := Predict(Features{Package: "p", InputBytes: 100 << 30}, "", h, nil)
	if in.Confidence == ConfLow {
		t.Errorf("in-range estimate from 24 clean runs should not be low: %+v", in)
	}
	if out.Confidence != ConfLow || !contains(out.Detail, "extrapolating") {
		t.Errorf("%+v", out)
	}
	if out.P80/out.P50 <= in.P80/in.P50 {
		t.Error("extrapolation must widen the interval")
	}
}

func TestPredictHeuristicCalibratedOnPool(t *testing.T) {
	var pool []Sample
	for i := 0; i < 8; i++ { // other packages: 2 s per MiB
		b := float64(int64(10<<20) * int64(i+1))
		pool = append(pool, Sample{Package: "x", InputBytes: b, Seconds: 2 * b / (1 << 20)})
	}
	e := Predict(Features{Package: "new", InputBytes: 10 << 20}, "", nil, pool)
	if e.Basis != BasisHeuristic || math.Abs(e.P50-20) > 0.5 || e.N != 8 || e.Confidence != ConfLow || !contains(e.Detail, "calibrated") {
		t.Errorf("%+v", e)
	}
	if e.P80 < 2.5*e.P50 {
		t.Errorf("a cross-package prior must stay wide: %+v", e)
	}
	// gpu and cpu pools are kept apart
	if e = Predict(Features{Package: "new", InputBytes: 10 << 20, UsesGPU: true}, "", nil, pool); contains(e.Detail, "calibrated") {
		t.Errorf("cpu runs calibrated a gpu guest: %+v", e)
	}
}

func TestWorkerClass(t *testing.T) {
	if WorkerClass("Apple M4", "arm64", 10) != "gpu:Apple M4" || WorkerClass("", "arm64", 10) != "cpu:arm64/10" || WorkerClass("", "", 0) != "" {
		t.Error("WorkerClass")
	}
}
