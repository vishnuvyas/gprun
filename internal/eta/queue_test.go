package eta

import (
	"math"
	"testing"
)

func known(p50, p80 float64) Dur {
	return Dur{Known: true, P50: p50, P80: p80, Conf: ConfMedium, Basis: "history-regression"}
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

var oneWorker = []SimWorker{{ID: "w", CPU: 2, GPU: 0}}

func TestQueueSimFIFOOnOneSlot(t *testing.T) {
	ws := []SimWorker{{ID: "w", CPU: 1}}
	run := []SimRun{{Worker: "w", CPU: 1, Remaining: known(100, 150)}}
	q := []SimJob{
		{ID: "a", CPU: 1, Dur: known(60, 90), Eligible: []string{"w"}},
		{ID: "b", CPU: 1, Dur: known(30, 45), Eligible: []string{"w"}},
	}
	r := SimulateQueue(ws, run, q)
	a, b := r["a"], r["b"]
	if !a.StartKnown || !near(a.Start50, 100) || !near(a.Start80, 150) || !near(a.Finish50, 160) || !near(a.Finish80, 240) {
		t.Errorf("a: %+v", a)
	}
	if !b.StartKnown || !near(b.Start50, 160) || !near(b.Start80, 240) || !near(b.Finish50, 190) {
		t.Errorf("b: %+v", b)
	}
	if a.Confidence != ConfMedium || a.StartsNow {
		t.Errorf("%+v", a)
	}
}

func TestQueueSimFreeSlotsNow(t *testing.T) {
	r := SimulateQueue(oneWorker, nil, []SimJob{{ID: "a", CPU: 1, Dur: known(10, 20), Eligible: []string{"w"}}})
	a := r["a"]
	if !a.StartKnown || a.Start50 != 0 || !a.StartsNow || a.Confidence != ConfMedium || !near(a.Finish50, 10) {
		t.Errorf("%+v", a)
	}
}

// A 2-core job at the head of the queue holds back a 1-core job behind it (they cannot overlap
// with the running 1-core job), exactly like the scheduler's order; the later 1-core job fits in
// beside the running one only if that does not delay the wide job (conservative backfilling).
func TestQueueSimMultiSlotAndOrder(t *testing.T) {
	run := []SimRun{{Worker: "w", CPU: 1, Remaining: known(100, 100)}}
	q := []SimJob{
		{ID: "wide", CPU: 2, Dur: known(50, 50), Eligible: []string{"w"}},
		{ID: "short", CPU: 1, Dur: known(60, 60), Eligible: []string{"w"}},
		{ID: "tiny", CPU: 1, Dur: known(10, 10), Eligible: []string{"w"}},
	}
	r := SimulateQueue(oneWorker, run, q)
	if !near(r["wide"].Start50, 100) || !near(r["wide"].Finish50, 150) {
		t.Errorf("wide: %+v", r["wide"])
	}
	// "short" would overlap the wide job's slot use if started at 0 (0..60 vs wide at 100..150: no
	// overlap!) so it may start at once beside the running job
	if !near(r["short"].Start50, 0) {
		t.Errorf("short should backfill now: %+v", r["short"])
	}
	// tiny: 1 cpu is busy with the running job and short until 60/100: starts when short ends
	if !r["tiny"].StartKnown || !near(r["tiny"].Start50, 60) {
		t.Errorf("tiny: %+v", r["tiny"])
	}
	// a long job that WOULD collide with the wide job must wait behind it
	q2 := []SimJob{
		{ID: "wide", CPU: 2, Dur: known(50, 50), Eligible: []string{"w"}},
		{ID: "long", CPU: 1, Dur: known(500, 500), Eligible: []string{"w"}},
	}
	r = SimulateQueue(oneWorker, run, q2)
	if !near(r["long"].Start50, 150) {
		t.Errorf("long must not delay the job ahead of it: %+v", r["long"])
	}
}

func TestQueueSimGPUSlotAndEligibility(t *testing.T) {
	ws := []SimWorker{{ID: "cpuonly", CPU: 4}, {ID: "gpu", CPU: 2, GPU: 1}}
	run := []SimRun{{Worker: "gpu", CPU: 1, GPU: true, Remaining: known(40, 60)}}
	q := []SimJob{
		{ID: "g", CPU: 1, GPU: true, Dur: known(10, 10), Eligible: []string{"cpuonly", "gpu"}}, // cpuonly cannot hold a GPU job
		{ID: "c", CPU: 1, Dur: known(10, 10), Eligible: []string{"cpuonly", "gpu"}},
		{ID: "pinned", CPU: 1, Dur: known(10, 10), Eligible: nil},
	}
	r := SimulateQueue(ws, run, q)
	if !near(r["g"].Start50, 40) || !near(r["g"].Start80, 60) {
		t.Errorf("gpu job waits for the GPU slot: %+v", r["g"])
	}
	if r["c"].Start50 != 0 {
		t.Errorf("cpu job runs now on the cpu worker: %+v", r["c"])
	}
	if r["pinned"].StartKnown || r["pinned"].Detail == "" {
		t.Errorf("no eligible worker: %+v", r["pinned"])
	}
}

func TestQueueSimUnknownIngredients(t *testing.T) {
	ws := []SimWorker{{ID: "w", CPU: 1}}
	// the running job's remaining time is unknown: nothing behind it can be placed
	run := []SimRun{{Worker: "w", CPU: 1, Remaining: Dur{}}}
	q := []SimJob{
		{ID: "a", CPU: 1, Dur: known(10, 15), Eligible: []string{"w"}},
		{ID: "b", CPU: 1, Dur: known(10, 15), Eligible: []string{"w"}},
	}
	r := SimulateQueue(ws, run, q)
	for _, id := range []string{"a", "b"} {
		if r[id].StartKnown || r[id].FinishKnown || !r[id].WaitsForUnknown || r[id].Detail == "" {
			t.Errorf("%s: %+v", id, r[id])
		}
	}
	// a queued job with no estimate of its own: its start is known, its finish is not, and the job
	// behind it (which has to wait for it) is unknown
	run = []SimRun{{Worker: "w", CPU: 1, Remaining: known(30, 40)}}
	q = []SimJob{
		{ID: "x", CPU: 1, Dur: Dur{}, Eligible: []string{"w"}},
		{ID: "y", CPU: 1, Dur: known(10, 15), Eligible: []string{"w"}},
	}
	r = SimulateQueue(ws, run, q)
	if !r["x"].StartKnown || !near(r["x"].Start50, 30) || r["x"].FinishKnown {
		t.Errorf("x: %+v", r["x"])
	}
	if r["y"].StartKnown {
		t.Errorf("y waits behind a job of unknown length and must be unknown: %+v", r["y"])
	}
	// but an unknown job on one worker does not poison a job that goes to another worker
	ws2 := []SimWorker{{ID: "w", CPU: 1}, {ID: "v", CPU: 1}}
	run = []SimRun{{Worker: "w", CPU: 1, Remaining: Dur{}}}
	q = []SimJob{{ID: "z", CPU: 1, Dur: known(5, 8), Eligible: []string{"w", "v"}}}
	r = SimulateQueue(ws2, run, q)
	if !r["z"].StartKnown || r["z"].Start50 != 0 || !r["z"].StartsNow {
		t.Errorf("z has a free worker: %+v", r["z"])
	}
}

func TestQueueSimConfidenceIsTheWeakestLink(t *testing.T) {
	ws := []SimWorker{{ID: "w", CPU: 1}}
	weak := Dur{Known: true, P50: 100, P80: 400, Conf: ConfLow, Basis: "heuristic"}
	run := []SimRun{{Worker: "w", CPU: 1, Remaining: weak}}
	strong := Dur{Known: true, P50: 10, P80: 11, Conf: ConfHigh, Basis: "history-regression"}
	r := SimulateQueue(ws, run, []SimJob{{ID: "a", CPU: 1, Dur: strong, Eligible: []string{"w"}}})["a"]
	if r.Confidence != ConfLow || r.Basis != "heuristic" {
		t.Errorf("%+v", r)
	}
	if !near(r.Start50, 100) || !near(r.Start80, 400) {
		t.Errorf("interval comes from the p50 and p80 passes: %+v", r)
	}
}
