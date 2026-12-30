package eta

import (
	"math"
	"testing"
)

func TestScore(t *testing.T) {
	runs := []Run{
		{Package: "a", Actual: 100, PriorP50: 120, PriorP80: 150, PriorBasis: BasisHistoryRegression, Live: [3]float64{110, 105, 100}},
		{Package: "a", Actual: 100, PriorP50: 80, PriorP80: 95, PriorBasis: BasisHistoryRegression, Live: [3]float64{0, 100, 100}},
		{Package: "a", Actual: 50, PriorP50: 0}, // no estimate was made
		{Package: "b", Actual: 10, PriorP50: 10, PriorP80: 12, PriorBasis: BasisHeuristic},
		{Package: "a", Actual: 0, PriorP50: 5}, // unusable
	}
	rows := Score(runs)
	get := func(pkg, stage string) *Accuracy {
		for i := range rows {
			if rows[i].Package == pkg && rows[i].Stage == stage {
				return &rows[i]
			}
		}
		return nil
	}
	p := get("a", StagePrior)
	if p == nil || p.N != 2 || math.Abs(p.MAPE-0.2) > 1e-9 || math.Abs(p.Bias-0) > 1e-9 || !p.HasCoverage || p.Coverage != 0.5 || p.Basis != BasisHistoryRegression {
		t.Errorf("prior a: %+v", p)
	}
	l25 := get("a", StageLive25)
	if l25 == nil || l25.N != 1 || math.Abs(l25.MAPE-0.1) > 1e-9 || math.Abs(l25.Bias-0.1) > 1e-9 || l25.HasCoverage {
		t.Errorf("live25: %+v", l25)
	}
	if l50 := get("a", StageLive50); l50 == nil || l50.N != 2 || math.Abs(l50.MAPE-0.025) > 1e-9 {
		t.Errorf("live50: %+v", l50)
	}
	if b := get("b", StagePrior); b == nil || b.MAPE != 0 || b.Coverage != 1 {
		t.Errorf("b: %+v", b)
	}
	// ordering: package, then stage
	if rows[0].Package != "a" || rows[0].Stage != StagePrior || rows[len(rows)-1].Package != "b" {
		t.Errorf("%+v", rows)
	}
}
