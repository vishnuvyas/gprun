// Package eta estimates how long jobs run (DIST.md section 15): a runtime prior from the job's
// features and the history of earlier runs, a live remaining-time estimate from the guest's
// progress, a best-effort simulation of the queue, and the accuracy accounting that tells whether
// any of it is worth believing.
//
// Everything here is pure computation (no I/O, no clocks of its own), so it is tested with
// synthetic histories and scripted progress. The rule throughout: say "unknown" rather than invent
// a number, and never report an interval narrower than the evidence supports.
package eta

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

// Estimate bases, best evidence first.
const (
	BasisHistoryRegression = "history-regression"
	BasisHistorySame       = "history-same-package"
	BasisHint              = "hint"
	BasisHeuristic         = "heuristic"
	BasisNone              = "none"
)

// Confidence levels.
const (
	ConfLow    = "low"
	ConfMedium = "medium"
	ConfHigh   = "high"
)

// Tunables (documented in DIST.md section 15).
const (
	MinModelSamples   = 3 // fewer same-package runs are used only as a wide, low-confidence median
	MinStratumSamples = 6 // runs on the same worker class needed to stratify by it
	MinPoolSamples    = 5 // runs of other packages needed to calibrate the heuristic prior
	empiricalFrom     = 25
	sigmaFloor        = 0.05 // never claim better than ~5 % log-scale precision
	ridgeLambda       = 0.05
)

// Hint is what the submitter or the package author says about the runtime.
type Hint struct {
	ExpectedSeconds float64 // whole active runtime
	FixedSeconds    float64 // + SecondsPerMiB * input MiB
	SecondsPerMiB   float64
}

// Features are the inputs of an estimate.
type Features struct {
	Package    string
	WasmSHA    string
	UsesGPU    bool
	InputBytes float64
	Numeric    map[string]float64
	Hint       *Hint
}

// Sample is one finished run in the history.
type Sample struct {
	Package    string
	WasmSHA    string
	Class      string // worker class the run used ("gpu:Apple M4", "cpu:arm64/10"); "" = unknown
	UsesGPU    bool
	InputBytes float64
	Numeric    map[string]float64
	Seconds    float64 // active runtime (queue and paused time excluded)
}

// Estimate is a runtime estimate. Known=false means "cannot say" and the numbers are zero.
type Estimate struct {
	Known       bool
	P50, P80    float64 // seconds of active runtime
	Basis       string
	N           int
	Confidence  string
	Detail      string
	WorkerClass string
}

// Unknown is the estimate for "no idea".
func Unknown(detail string) Estimate {
	return Estimate{Basis: BasisNone, Confidence: ConfLow, Detail: detail}
}

// WorkerClass names the hardware class a run used: the GPU for a job that held a GPU slot,
// otherwise the CPU architecture and core count.
func WorkerClass(gpuName, arch string, cores int) string {
	if gpuName != "" {
		return "gpu:" + gpuName
	}
	if arch == "" && cores == 0 {
		return ""
	}
	return fmt.Sprintf("cpu:%s/%d", arch, cores)
}

// Predict estimates the active runtime of a job with features f on a worker of the given class ("" =
// not known yet). hist is the run history (only runs of f.Package are used; others are ignored) and
// pool the runs of other packages, used to calibrate the cross-package heuristic (may be nil).
//
// Order of preference: regression / median on the history of the same package (3 or more runs), then
// the submitter's hint, then 1-2 earlier runs of the package (median, very wide), then a
// bytes-per-second heuristic prior, then "unknown". The hint ranks above the heuristic and above a
// one-or-two-run history because it is an explicit statement about this job.
func Predict(f Features, class string, hist, pool []Sample) Estimate {
	same, notes := selectSamples(f, class, hist)
	if len(same) >= MinModelSamples {
		return fitHistory(f, same, notes)
	}
	if e, ok := hintEstimate(f); ok {
		if len(same) > 0 {
			e.Detail += fmt.Sprintf("; %d earlier run(s) of this package are too few to model", len(same))
		}
		return e
	}
	if len(same) > 0 {
		return fewRuns(same, notes)
	}
	return heuristic(f, pool)
}

func selectSamples(f Features, class string, hist []Sample) ([]Sample, []string) {
	var same []Sample
	for _, s := range hist {
		if s.Package == f.Package && s.Seconds > 0 && !math.IsNaN(s.Seconds) && !math.IsInf(s.Seconds, 0) {
			same = append(same, s)
		}
	}
	var notes []string
	if f.WasmSHA != "" && len(same) > 0 {
		var sw []Sample
		for _, s := range same {
			if s.WasmSHA == f.WasmSHA {
				sw = append(sw, s)
			}
		}
		switch {
		case len(sw) >= MinModelSamples:
			if len(sw) < len(same) {
				notes = append(notes, fmt.Sprintf("only runs of this exact wasm build (%d of %d)", len(sw), len(same)))
			}
			same = sw
		case len(sw) < len(same):
			notes = append(notes, "includes runs of other builds of the package")
		}
	}
	if class != "" && len(same) > 0 {
		var sc []Sample
		for _, s := range same {
			if s.Class == class {
				sc = append(sc, s)
			}
		}
		switch {
		case len(sc) >= MinStratumSamples:
			same = sc
			notes = append(notes, "stratified by worker class "+class)
		default:
			notes = append(notes, fmt.Sprintf("pooled across worker classes (%d run(s) on %s, %d needed to stratify)", len(sc), class, MinStratumSamples))
		}
	}
	return same, notes
}

// ---- history models ----

type column struct {
	name string
	val  func(inputBytes float64, num map[string]float64) float64
}

func logBytes(b float64) float64 { return math.Log1p(math.Max(b, 0)) }

func columnsFor(f Features, same []Sample) []column {
	var cols []column
	spread := func(get func(Sample) float64) bool {
		lo, hi := math.Inf(1), math.Inf(-1)
		for _, s := range same {
			v := get(s)
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return false
			}
			lo, hi = math.Min(lo, v), math.Max(hi, v)
		}
		return hi-lo > 0.05
	}
	if spread(func(s Sample) float64 { return logBytes(s.InputBytes) }) {
		cols = append(cols, column{"input_bytes", func(b float64, _ map[string]float64) float64 { return logBytes(b) }})
	}
	var keys []string
	for k, qv := range f.Numeric {
		if qv <= 0 || math.IsNaN(qv) || math.IsInf(qv, 0) {
			continue
		}
		ok := true
		for _, s := range same {
			if v, has := s.Numeric[k]; !has || v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) {
				ok = false
				break
			}
		}
		if ok {
			k := k
			if spread(func(s Sample) float64 { return math.Log(s.Numeric[k]) }) {
				keys = append(keys, k)
			}
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		k := k
		cols = append(cols, column{k, func(_ float64, num map[string]float64) float64 { return math.Log(num[k]) }})
	}
	// at least 2 residual degrees of freedom: p <= n-3
	if maxP := len(same) - 3; len(cols) > maxP {
		if maxP < 0 {
			maxP = 0
		}
		cols = cols[:maxP]
	}
	return cols
}

type model struct {
	cols    []column
	mean    []float64
	std     []float64
	lo, hi  []float64 // training range of each raw column
	beta    []float64 // intercept first, then one per column (standardized)
	inv     [][]float64
	loo     []float64 // leave-one-out residuals (log scale)
	sigma   float64   // RMS of loo
	r2      float64
	sdY     float64
	hbar    float64 // mean leverage
	samples []Sample
}

func fitModel(cols []column, same []Sample) *model {
	n, p := len(same), len(cols)
	m := &model{cols: cols, samples: same, mean: make([]float64, p), std: make([]float64, p), lo: make([]float64, p), hi: make([]float64, p)}
	raw := make([][]float64, n)
	y := make([]float64, n)
	for i, s := range same {
		raw[i] = make([]float64, p)
		for j, c := range cols {
			raw[i][j] = c.val(s.InputBytes, s.Numeric)
		}
		y[i] = math.Log(s.Seconds)
	}
	for j := 0; j < p; j++ {
		m.lo[j], m.hi[j] = math.Inf(1), math.Inf(-1)
		for i := 0; i < n; i++ {
			m.mean[j] += raw[i][j] / float64(n)
			m.lo[j], m.hi[j] = math.Min(m.lo[j], raw[i][j]), math.Max(m.hi[j], raw[i][j])
		}
		for i := 0; i < n; i++ {
			d := raw[i][j] - m.mean[j]
			m.std[j] += d * d / float64(n)
		}
		m.std[j] = math.Sqrt(m.std[j])
		if m.std[j] < 1e-9 {
			m.std[j] = 1
		}
	}
	X := make([][]float64, n)
	for i := range X {
		X[i] = make([]float64, p+1)
		X[i][0] = 1
		for j := 0; j < p; j++ {
			X[i][j+1] = (raw[i][j] - m.mean[j]) / m.std[j]
		}
	}
	A := make([][]float64, p+1)
	b := make([]float64, p+1)
	for a := range A {
		A[a] = make([]float64, p+1)
		for i := 0; i < n; i++ {
			b[a] += X[i][a] * y[i]
			for c := range A[a] {
				A[a][c] += X[i][a] * X[i][c]
			}
		}
		if a > 0 {
			A[a][a] += ridgeLambda
		}
	}
	inv, ok := invert(A)
	if !ok {
		return nil
	}
	m.inv = inv
	m.beta = make([]float64, p+1)
	for a := range inv {
		for c := range inv[a] {
			m.beta[a] += inv[a][c] * b[c]
		}
	}
	var sse, sst, ymean float64
	for _, v := range y {
		ymean += v / float64(n)
	}
	m.loo = make([]float64, n)
	var hsum, loo2 float64
	for i := 0; i < n; i++ {
		pred := dot(m.beta, X[i])
		res := y[i] - pred
		sse += res * res
		sst += (y[i] - ymean) * (y[i] - ymean)
		h := quad(inv, X[i])
		hsum += h
		if h > 0.99 {
			h = 0.99
		}
		m.loo[i] = res / (1 - h)
		loo2 += m.loo[i] * m.loo[i]
	}
	m.sigma = math.Sqrt(loo2 / float64(n))
	if sst > 1e-12 {
		m.r2 = 1 - sse/sst
	} else {
		m.r2 = 1
	}
	m.sdY = math.Sqrt(sst / float64(n-1))
	m.hbar = hsum / float64(n)
	return m
}

func dot(a, b []float64) float64 {
	var s float64
	for i := range a {
		s += a[i] * b[i]
	}
	return s
}

func quad(M [][]float64, x []float64) float64 {
	var s float64
	for i := range M {
		for j := range M[i] {
			s += x[i] * M[i][j] * x[j]
		}
	}
	return s
}

// invert returns the inverse of a small square matrix (Gauss-Jordan with partial pivoting).
func invert(A [][]float64) ([][]float64, bool) {
	n := len(A)
	M := make([][]float64, n)
	for i := range M {
		M[i] = make([]float64, 2*n)
		copy(M[i], A[i])
		M[i][n+i] = 1
	}
	for c := 0; c < n; c++ {
		piv := c
		for r := c + 1; r < n; r++ {
			if math.Abs(M[r][c]) > math.Abs(M[piv][c]) {
				piv = r
			}
		}
		if math.Abs(M[piv][c]) < 1e-12 {
			return nil, false
		}
		M[c], M[piv] = M[piv], M[c]
		d := M[c][c]
		for k := range M[c] {
			M[c][k] /= d
		}
		for r := 0; r < n; r++ {
			if r == c {
				continue
			}
			f := M[r][c]
			if f == 0 {
				continue
			}
			for k := range M[r] {
				M[r][k] -= f * M[c][k]
			}
		}
	}
	out := make([][]float64, n)
	for i := range out {
		out[i] = M[i][n:]
	}
	return out, true
}

// t80 is the 80th percentile of Student's t for df degrees of freedom.
func t80(df int) float64 {
	tab := []struct {
		df int
		v  float64
	}{{1, 1.376}, {2, 1.061}, {3, 0.978}, {4, 0.941}, {5, 0.920}, {6, 0.906}, {7, 0.896}, {8, 0.889}, {9, 0.883},
		{10, 0.879}, {12, 0.873}, {15, 0.866}, {20, 0.860}, {25, 0.856}, {30, 0.854}, {60, 0.848}}
	if df < 1 {
		df = 1
	}
	v := 0.8416
	for _, e := range tab {
		if df <= e.df {
			return e.v
		}
	}
	return v
}

func quantile(sorted []float64, q float64) float64 {
	if len(sorted) == 0 {
		return math.NaN()
	}
	pos := q * float64(len(sorted)-1)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	if lo == hi {
		return sorted[lo]
	}
	return sorted[lo] + (sorted[hi]-sorted[lo])*(pos-float64(lo))
}

func median(v []float64) float64 {
	c := append([]float64(nil), v...)
	sort.Float64s(c)
	return quantile(c, 0.5)
}

func stdev(v []float64) float64 {
	if len(v) < 2 {
		return 0
	}
	var m float64
	for _, x := range v {
		m += x / float64(len(v))
	}
	var s float64
	for _, x := range v {
		s += (x - m) * (x - m)
	}
	return math.Sqrt(s / float64(len(v)-1))
}

func fitHistory(f Features, same []Sample, notes []string) Estimate {
	n := len(same)
	logs := make([]float64, n)
	for i, s := range same {
		logs[i] = math.Log(s.Seconds)
	}
	cols := columnsFor(f, same)
	var m *model
	if len(cols) > 0 {
		m = fitModel(cols, same)
	}
	est := Estimate{Known: true, N: n}
	switch {
	case m != nil && m.r2 >= 0.5 && m.sigma <= 0.8*m.sdY:
		// the regression explains the runtimes better than their plain spread does
		x := make([]float64, len(cols)+1)
		x[0] = 1
		excess := 0.0
		for j, c := range cols {
			q := c.val(f.InputBytes, f.Numeric)
			x[j+1] = (q - m.mean[j]) / m.std[j]
			excess = math.Max(excess, math.Max(m.lo[j]-q, q-m.hi[j]))
		}
		mu := dot(m.beta, x)
		hq := quad(m.inv, x)
		scale := math.Sqrt((1 + hq) / (1 + m.hbar))
		sigma := math.Max(m.sigma, sigmaFloor) * scale
		p50, p80 := mu, mu+t80(n-len(cols)-1)*sigma
		if n >= empiricalFrom {
			r := append([]float64(nil), m.loo...)
			sort.Float64s(r)
			med := quantile(r, 0.5)
			p50 = mu + med*scale
			p80 = mu + quantile(r, 0.8)*scale
			if p80-p50 < 0.5*sigma { // a lumpy sample must not give a thinner interval than the spread supports
				p80 = p50 + 0.5*sigma
			}
		}
		est.Basis = BasisHistoryRegression
		est.P50, est.P80 = math.Exp(p50), math.Exp(p80)
		names := make([]string, len(cols))
		for j, c := range cols {
			names[j] = c.name
		}
		est.Detail = fmt.Sprintf("log-log ridge regression on %s; n=%d, R2=%.2f, leave-one-out error %.0f%%", strings.Join(names, ", "), n, m.r2, 100*(math.Exp(m.sigma)-1))
		est.Confidence = confidence(n, sigma)
		if excess > 0.7 {
			est.Confidence = ConfLow
			est.Detail += fmt.Sprintf("; extrapolating %.1fx beyond the sizes seen", math.Exp(excess))
			est.P80 = math.Exp(p50 + (p80-p50)*(1+excess/2))
		}
	case len(cols) > 0:
		est = neighbours(f, same, cols, m)
	default:
		mu := median(logs)
		sd := math.Max(stdev(logs), sigmaFloor)
		p80 := mu + t80(n-1)*sd*math.Sqrt(1+1/float64(n))
		if n >= empiricalFrom {
			s := append([]float64(nil), logs...)
			sort.Float64s(s)
			p80 = quantile(s, 0.8)
		}
		est.Basis = BasisHistorySame
		est.P50, est.P80 = math.Exp(mu), math.Exp(p80)
		est.Detail = fmt.Sprintf("median of %d earlier runs; nothing varies between them that could explain the runtime (same input size and parameters)", n)
		est.Confidence = confidence(n, sd)
	}
	if len(notes) > 0 {
		est.Detail += "; " + strings.Join(notes, "; ")
	}
	if est.P80 < est.P50*1.02 {
		est.P80 = est.P50 * 1.02
	}
	return est
}

// neighbours is the fallback when the regression does not explain the runtimes: the median of the
// runs with the most similar input size.
func neighbours(f Features, same []Sample, cols []column, m *model) Estimate {
	n := len(same)
	k := min(5, n)
	type nb struct{ d, s float64 }
	nbs := make([]nb, n)
	q := logBytes(f.InputBytes)
	for i, s := range same {
		nbs[i] = nb{math.Abs(logBytes(s.InputBytes) - q), s.Seconds}
	}
	sort.SliceStable(nbs, func(a, b int) bool { return nbs[a].d < nbs[b].d })
	secs := make([]float64, k)
	for i := 0; i < k; i++ {
		secs[i] = nbs[i].s
	}
	sort.Float64s(secs)
	p50 := quantile(secs, 0.5)
	logsec := make([]float64, k)
	for i, v := range secs {
		logsec[i] = math.Log(v)
	}
	sd := math.Max(stdev(logsec), sigmaFloor)
	p80 := math.Max(quantile(secs, 0.8), p50*math.Exp(t80(k-1)*sd*math.Sqrt(1+1/float64(k))))
	e := Estimate{Known: true, N: n, Basis: BasisHistorySame, P50: p50, P80: p80}
	why := "no usable regression"
	if m != nil {
		why = fmt.Sprintf("the regression fit is poor (R2=%.2f, leave-one-out error %.0f%%)", m.r2, 100*(math.Exp(m.sigma)-1))
	}
	e.Detail = fmt.Sprintf("median of the %d runs with the most similar input size (of %d); %s", k, n, why)
	e.Confidence = ConfLow
	if n >= 8 && sd < 0.3 {
		e.Confidence = ConfMedium
	}
	return e
}

func confidence(n int, sigma float64) string {
	switch {
	case n >= 20 && sigma <= 0.25:
		return ConfHigh
	case n >= 8 && sigma <= 0.6:
		return ConfMedium
	}
	return ConfLow
}

// fewRuns: one or two earlier runs of the package. Not scaled by input size (two points do not
// make a trend), so the interval is wide.
func fewRuns(same []Sample, notes []string) Estimate {
	logs := make([]float64, len(same))
	for i, s := range same {
		logs[i] = math.Log(s.Seconds)
	}
	mu := median(logs)
	sd := math.Max(stdev(logs), math.Log(2.5))
	e := Estimate{Known: true, N: len(same), Basis: BasisHistorySame, Confidence: ConfLow,
		P50: math.Exp(mu), P80: math.Exp(mu + 0.8416*sd*1.5)}
	e.Detail = fmt.Sprintf("only %d earlier run(s) of this package (%d needed to model); not scaled for input size", len(same), MinModelSamples)
	if len(notes) > 0 {
		e.Detail += "; " + strings.Join(notes, "; ")
	}
	return e
}

// ---- hint and heuristic ----

func hintEstimate(f Features) (Estimate, bool) {
	h := f.Hint
	if h == nil {
		return Estimate{}, false
	}
	var p50 float64
	var what string
	switch {
	case h.ExpectedSeconds > 0:
		p50, what = h.ExpectedSeconds, "the submitter's expected duration"
	case h.FixedSeconds > 0 || h.SecondsPerMiB > 0:
		p50 = h.FixedSeconds + h.SecondsPerMiB*f.InputBytes/(1<<20)
		what = fmt.Sprintf("the package's eta_hint (%.3gs + %.3gs/MiB of input)", h.FixedSeconds, h.SecondsPerMiB)
	default:
		return Estimate{}, false
	}
	if p50 <= 0 || math.IsNaN(p50) || math.IsInf(p50, 0) {
		return Estimate{}, false
	}
	return Estimate{Known: true, P50: p50, P80: p50 * 1.5, Basis: BasisHint, Confidence: ConfLow,
		Detail: "taken from " + what + "; the 80 % bound is a flat +50 %, not a measurement"}, true
}

// Built-in throughput priors, used only when nothing better exists. They are guesses; the interval
// says so.
const (
	cpuMiBPerSecond = 20.0
	gpuMiBPerSecond = 100.0
	cpuFixedSeconds = 2.0
	gpuFixedSeconds = 5.0
)

func heuristic(f Features, pool []Sample) Estimate {
	mib := f.InputBytes / (1 << 20)
	if mib <= 0 {
		return Unknown("no run history, no hint, and no input size to scale a throughput prior by")
	}
	var perMiB []float64
	for _, s := range pool {
		if s.UsesGPU == f.UsesGPU && s.InputBytes >= 1<<20 && s.Seconds > 0 {
			perMiB = append(perMiB, math.Log(s.Seconds/(s.InputBytes/(1<<20))))
		}
	}
	kind := "cpu"
	if f.UsesGPU {
		kind = "gpu"
	}
	if len(perMiB) >= MinPoolSamples {
		mu := median(perMiB)
		dev := make([]float64, len(perMiB))
		for i, v := range perMiB {
			dev[i] = math.Abs(v - mu)
		}
		sd := math.Max(1.4826*median(dev), math.Log(3))
		p50 := math.Exp(mu) * mib
		return Estimate{Known: true, P50: p50, P80: p50 * math.Exp(t80(len(perMiB)-1)*sd), Basis: BasisHeuristic, N: len(perMiB), Confidence: ConfLow,
			Detail: fmt.Sprintf("throughput prior (%.3g s/MiB) calibrated on %d runs of other %s packages; a different package can differ by orders of magnitude", math.Exp(mu), len(perMiB), kind)}
	}
	rate, fixed := cpuMiBPerSecond, cpuFixedSeconds
	if f.UsesGPU {
		rate, fixed = gpuMiBPerSecond, gpuFixedSeconds
	}
	p50 := fixed + mib/rate
	return Estimate{Known: true, P50: p50, P80: p50 * 4.2, Basis: BasisHeuristic, Confidence: ConfLow,
		Detail: fmt.Sprintf("built-in guess: %.0f MiB/s for a %s guest + %.0fs; no history for this package, so treat as an order of magnitude", rate, kind, fixed)}
}
