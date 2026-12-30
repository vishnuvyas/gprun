package eta

import (
	"math"
	"math/rand"
	"testing"
)

// synth draws a run of a package whose runtime is a * bytes^b * steps^c * lognormal(sigma).
type synth struct {
	a, b, c, sigma float64
	steps          bool
	class          string
	classFactor    map[string]float64
}

func (g synth) draw(r *rand.Rand, class string) Sample {
	bytes := math.Exp(math.Log(1<<20) + r.Float64()*math.Log(1024)) // 1 MiB .. 1 GiB, log-uniform
	s := Sample{Package: "p", Class: class, InputBytes: bytes}
	t := g.a * math.Pow(bytes, g.b)
	if g.steps {
		st := math.Exp(math.Log(10) + r.Float64()*math.Log(100))
		s.Numeric = map[string]float64{"p.steps": st}
		t *= math.Pow(st, g.c)
	}
	if f, ok := g.classFactor[class]; ok {
		t *= f
	}
	s.Seconds = t * math.Exp(r.NormFloat64()*g.sigma)
	return s
}

func (g synth) hist(r *rand.Rand, n int, classes ...string) []Sample {
	var h []Sample
	for i := 0; i < n; i++ {
		c := ""
		if len(classes) > 0 {
			c = classes[i%len(classes)]
		}
		h = append(h, g.draw(r, c))
	}
	return h
}

type calib struct {
	medAbsLogErr float64 // median |log(p50/actual)|
	below50      float64 // fraction of runs <= p50
	cover80      float64 // fraction of runs <= p80
	n            int
	basis        map[string]int
}

// evaluate fits many independent histories of size n and scores every prediction on a fresh run.
func evaluate(g synth, n, histories, queries int, class string, classes ...string) calib {
	r := rand.New(rand.NewSource(int64(n)*7919 + 17))
	var errs []float64
	var below, cover, tot int
	basis := map[string]int{}
	for h := 0; h < histories; h++ {
		hist := g.hist(r, n, classes...)
		for q := 0; q < queries; q++ {
			s := g.draw(r, class)
			f := Features{Package: "p", InputBytes: s.InputBytes, Numeric: s.Numeric}
			e := Predict(f, class, hist, nil)
			basis[e.Basis]++
			if !e.Known {
				continue
			}
			tot++
			errs = append(errs, math.Abs(math.Log(e.P50/s.Seconds)))
			if s.Seconds <= e.P50 {
				below++
			}
			if s.Seconds <= e.P80 {
				cover++
			}
		}
	}
	return calib{medAbsLogErr: median(errs), below50: float64(below) / float64(tot), cover80: float64(cover) / float64(tot), n: tot, basis: basis}
}

// The estimator's p50 must be close to the truth and its p80 must cover about 80 % of new runs,
// across history sizes and noise levels. Small histories may over-cover (the interval is honest
// about the uncertainty of the fit) but must not under-cover by much.
func TestCalibrationSingleFeature(t *testing.T) {
	g := synth{a: 2e-7, b: 0.9, sigma: 0.15}
	cases := []struct {
		n            int
		maxMedErr    float64
		lo80, hi80   float64
		lo50, hi50   float64
		wantBasisReg bool
	}{
		{n: 8, maxMedErr: 0.14, lo80: 0.74, hi80: 0.88, lo50: 0.42, hi50: 0.58},
		{n: 20, maxMedErr: 0.125, lo80: 0.75, hi80: 0.86, lo50: 0.43, hi50: 0.57},
		{n: 50, maxMedErr: 0.12, lo80: 0.75, hi80: 0.85, lo50: 0.44, hi50: 0.56},
		{n: 200, maxMedErr: 0.115, lo80: 0.76, hi80: 0.85, lo50: 0.45, hi50: 0.55},
	}
	for _, c := range cases {
		got := evaluate(g, c.n, 40, 50, "")
		t.Logf("n=%3d: median |log err| %.3f (true noise median %.3f), p50 above-rate %.3f, p80 coverage %.3f, bases %v",
			c.n, got.medAbsLogErr, 0.6745*g.sigma, got.below50, got.cover80, got.basis)
		if got.medAbsLogErr > c.maxMedErr {
			t.Errorf("n=%d: p50 error %.3f > %.3f", c.n, got.medAbsLogErr, c.maxMedErr)
		}
		if got.cover80 < c.lo80 || got.cover80 > c.hi80 {
			t.Errorf("n=%d: p80 coverage %.3f outside [%.2f, %.2f]", c.n, got.cover80, c.lo80, c.hi80)
		}
		if got.below50 < c.lo50 || got.below50 > c.hi50 {
			t.Errorf("n=%d: p50 split %.3f outside [%.2f, %.2f]", c.n, got.below50, c.lo50, c.hi50)
		}
		if got.basis[BasisHistoryRegression] < got.n*9/10 {
			t.Errorf("n=%d: regression used for only %d of %d predictions: %v", c.n, got.basis[BasisHistoryRegression], got.n, got.basis)
		}
	}
}

func TestCalibrationNoisy(t *testing.T) {
	g := synth{a: 1e-6, b: 0.8, sigma: 0.4}
	for _, n := range []int{15, 60} {
		got := evaluate(g, n, 40, 50, "")
		t.Logf("sigma=0.4 n=%d: median |log err| %.3f, p80 coverage %.3f", n, got.medAbsLogErr, got.cover80)
		if got.cover80 < 0.72 || got.cover80 > 0.92 {
			t.Errorf("n=%d: p80 coverage %.3f", n, got.cover80)
		}
	}
}

func TestCalibrationTwoFeatures(t *testing.T) {
	g := synth{a: 1e-8, b: 0.7, c: 1.0, sigma: 0.12, steps: true}
	got := evaluate(g, 40, 40, 50, "")
	t.Logf("bytes+steps n=40: median |log err| %.3f, p80 coverage %.3f", got.medAbsLogErr, got.cover80)
	if got.medAbsLogErr > 0.12 || got.cover80 < 0.74 || got.cover80 > 0.9 {
		t.Errorf("%+v", got)
	}
	// ignoring the parameter would leave the huge steps-driven spread unexplained: check that the
	// model really uses it
	r := rand.New(rand.NewSource(1))
	hist := g.hist(r, 40)
	e := Predict(Features{Package: "p", InputBytes: 100 << 20, Numeric: map[string]float64{"p.steps": 50}}, "", hist, nil)
	if e.Basis != BasisHistoryRegression || !contains(e.Detail, "p.steps") {
		t.Errorf("%+v", e)
	}
}

// With no relation between input size and runtime the regression is rejected and the estimator
// falls back to nearest neighbours; the interval must still be honest.
func TestCalibrationPoorFitFallsBack(t *testing.T) {
	r := rand.New(rand.NewSource(5))
	var below, cover, tot int
	fell := 0
	for h := 0; h < 40; h++ {
		var hist []Sample
		for i := 0; i < 20; i++ {
			b := math.Exp(math.Log(1<<20) + r.Float64()*math.Log(1024))
			hist = append(hist, Sample{Package: "p", InputBytes: b, Seconds: 30 * math.Exp(r.NormFloat64()*0.3)})
		}
		for q := 0; q < 40; q++ {
			b := math.Exp(math.Log(1<<20) + r.Float64()*math.Log(1024))
			actual := 30 * math.Exp(r.NormFloat64()*0.3)
			e := Predict(Features{Package: "p", InputBytes: b}, "", hist, nil)
			if !e.Known {
				t.Fatal("unknown")
			}
			if e.Basis == BasisHistorySame {
				fell++
			}
			tot++
			if actual <= e.P50 {
				below++
			}
			if actual <= e.P80 {
				cover++
			}
		}
	}
	t.Logf("poor fit: fallback used %d/%d, p50 split %.3f, p80 coverage %.3f", fell, tot, float64(below)/float64(tot), float64(cover)/float64(tot))
	if fell < tot*8/10 {
		t.Errorf("regression was not rejected for %d of %d predictions", tot-fell, tot)
	}
	if c := float64(cover) / float64(tot); c < 0.70 || c > 0.92 {
		t.Errorf("p80 coverage %.3f", c)
	}
}

// Worker classes differ by 4x. Stratifying recovers the right level per class when there are
// enough runs per class; with too few it pools and says so.
func TestStratifyByWorkerClass(t *testing.T) {
	g := synth{a: 2e-7, b: 0.9, sigma: 0.1, classFactor: map[string]float64{"gpu:fast": 0.25, "gpu:slow": 1}}
	r := rand.New(rand.NewSource(3))
	hist := g.hist(r, 60, "gpu:fast", "gpu:slow")
	var fastErr, slowErr, pooledErr []float64
	for i := 0; i < 100; i++ {
		for _, cl := range []string{"gpu:fast", "gpu:slow"} {
			s := g.draw(r, cl)
			f := Features{Package: "p", InputBytes: s.InputBytes}
			e := Predict(f, cl, hist, nil)
			if !contains(e.Detail, "stratified by worker class "+cl) {
				t.Fatalf("not stratified: %s", e.Detail)
			}
			err := math.Abs(math.Log(e.P50 / s.Seconds))
			if cl == "gpu:fast" {
				fastErr = append(fastErr, err)
			} else {
				slowErr = append(slowErr, err)
			}
			pooledErr = append(pooledErr, math.Abs(math.Log(Predict(f, "", hist, nil).P50/s.Seconds)))
		}
	}
	t.Logf("median |log err|: fast %.3f slow %.3f pooled %.3f", median(fastErr), median(slowErr), median(pooledErr))
	if median(fastErr) > 0.12 || median(slowErr) > 0.12 {
		t.Error("stratified estimates are off")
	}
	if median(pooledErr) < 2*median(fastErr) {
		t.Error("pooled estimates should be clearly worse when classes differ 4x (test setup wrong?)")
	}
	// too few runs in the class: pooled, and the detail says so
	few := append(g.hist(r, 20, "gpu:slow"), g.draw(r, "gpu:fast"), g.draw(r, "gpu:fast"))
	e := Predict(Features{Package: "p", InputBytes: 50 << 20}, "gpu:fast", few, nil)
	if !contains(e.Detail, "pooled across worker classes") {
		t.Errorf("%s", e.Detail)
	}
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexOf(s, sub) >= 0)
}
func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
