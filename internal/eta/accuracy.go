package eta

import (
	"math"
	"sort"
)

// Run is one finished run with the predictions that were made for it.
type Run struct {
	Package string
	Actual  float64 // active seconds
	// Prior estimate at the start of the run (P50 == 0: none was made).
	PriorP50, PriorP80 float64
	PriorBasis         string
	// Live predictions of the total active runtime when the run was 25/50/75 % done (0 = none).
	Live [3]float64
}

// Accuracy is one row of `gpurun eta-report`.
type Accuracy struct {
	Package     string
	Basis       string // basis of the prior; "" for live stages
	Stage       string // prior | live25 | live50 | live75
	N           int
	MAPE        float64 // mean |pred - actual| / actual
	Bias        float64 // mean (pred - actual) / actual
	HasCoverage bool
	Coverage    float64 // share of runs that finished within the predicted p80 (prior stage)
}

// Stage names.
const (
	StagePrior  = "prior"
	StageLive25 = "live25"
	StageLive50 = "live50"
	StageLive75 = "live75"
)

type accKey struct{ pkg, basis, stage string }

// Score aggregates runs into MAPE, bias and p80 coverage per package, basis and stage, sorted by
// package, stage, basis. Runs with a zero actual time are skipped.
func Score(runs []Run) []Accuracy {
	type acc struct {
		n, cov, covN int
		ape, bias    float64
	}
	m := map[accKey]*acc{}
	add := func(k accKey, pred, actual float64, hasP80 bool, p80 float64) {
		a := m[k]
		if a == nil {
			a = &acc{}
			m[k] = a
		}
		a.n++
		a.ape += math.Abs(pred-actual) / actual
		a.bias += (pred - actual) / actual
		if hasP80 {
			a.covN++
			if actual <= p80 {
				a.cov++
			}
		}
	}
	for _, r := range runs {
		if r.Actual <= 0 {
			continue
		}
		if r.PriorP50 > 0 {
			add(accKey{r.Package, r.PriorBasis, StagePrior}, r.PriorP50, r.Actual, r.PriorP80 > 0, r.PriorP80)
		}
		for i, st := range []string{StageLive25, StageLive50, StageLive75} {
			if r.Live[i] > 0 {
				add(accKey{r.Package, "", st}, r.Live[i], r.Actual, false, 0)
			}
		}
	}
	var out []Accuracy
	for k, a := range m {
		row := Accuracy{Package: k.pkg, Basis: k.basis, Stage: k.stage, N: a.n, MAPE: a.ape / float64(a.n), Bias: a.bias / float64(a.n)}
		if a.covN > 0 {
			row.HasCoverage, row.Coverage = true, float64(a.cov)/float64(a.covN)
		}
		out = append(out, row)
	}
	order := map[string]int{StagePrior: 0, StageLive25: 1, StageLive50: 2, StageLive75: 3}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Package != b.Package {
			return a.Package < b.Package
		}
		if order[a.Stage] != order[b.Stage] {
			return order[a.Stage] < order[b.Stage]
		}
		return a.Basis < b.Basis
	})
	return out
}
