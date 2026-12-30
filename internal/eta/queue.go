package eta

import (
	"math"
	"sort"
)

// Dur is a duration with its 50 % and 80 % values; Known=false means we cannot say.
type Dur struct {
	Known    bool
	P50, P80 float64
	Conf     string // confidence of the figure (low/medium/high)
	Basis    string // where it came from (live, prior basis, ...)
}

// SimWorker is the slot capacity of a connected worker that can take jobs.
type SimWorker struct {
	ID       string
	CPU, GPU int
}

// SimRun is a job that holds slots right now. Remaining is what is left of it.
type SimRun struct {
	Worker    string
	CPU       int
	GPU       bool
	Remaining Dur
}

// SimJob is a queued job in scheduling order (priority, then FIFO).
type SimJob struct {
	ID       string
	CPU      int
	GPU      bool
	Dur      Dur      // its own runtime (the prior)
	Eligible []string // workers that match its requirements, in preference order
}

// SimResult is the simulated start and finish of one queued job, in seconds from now.
type SimResult struct {
	StartKnown      bool
	Start50         float64
	Start80         float64
	FinishKnown     bool
	Finish50        float64
	Finish80        float64
	Confidence      string
	Basis           string
	Detail          string
	StartsNow       bool // free slots exist right now (the scheduler offers it momentarily)
	WaitsForUnknown bool
}

type interval struct {
	start, end float64
	endKnown   bool
	cpu, gpu   int
	conf       string
	basis      string
}

// SimulateQueue estimates when each queued job starts and finishes. It walks the queue in order
// (so higher priority and older jobs claim slots first), puts each job on the eligible worker where
// it can start earliest (without delaying jobs ahead of it: conservative backfilling), and does it
// twice, once with median and once with 80 % durations, to give an interval.
//
// A start is reported only when it does not depend on anything unknown: if some job whose runtime
// we cannot estimate (a running job with no prior, a queued job ahead with no estimate) could change
// the answer, the result is "unknown" and says why. The model is the scheduler's rules as documented
// (slots, priorities, FIFO), not a replay of its code: reservations for wide jobs, worker
// cooldowns, retries and jobs submitted or finishing meanwhile are not modelled, so the figures are
// estimates, not promises.
func SimulateQueue(workers []SimWorker, running []SimRun, queue []SimJob) map[string]SimResult {
	a := simulate(workers, running, queue, func(d Dur) float64 { return d.P50 })
	b := simulate(workers, running, queue, func(d Dur) float64 { return d.P80 })
	out := make(map[string]SimResult, len(queue))
	for _, j := range queue {
		x, y := a[j.ID], b[j.ID]
		r := SimResult{StartKnown: x.StartKnown && y.StartKnown, Confidence: x.Confidence, Basis: x.Basis, Detail: x.Detail,
			StartsNow: x.StartsNow, WaitsForUnknown: x.WaitsForUnknown}
		if !r.StartKnown {
			if !x.StartKnown {
				r.Detail = x.Detail
			} else {
				r.Detail = y.Detail
			}
			out[j.ID] = r
			continue
		}
		r.Start50, r.Start80 = x.Start, y.Start
		if j.Dur.Known {
			r.FinishKnown = true
			r.Finish50, r.Finish80 = r.Start50+j.Dur.P50, r.Start80+j.Dur.P80
			r.Confidence = minConf(r.Confidence, j.Dur.Conf)
		}
		out[j.ID] = r
	}
	return out
}

type simOut struct {
	StartKnown      bool
	Start           float64 // the start in this pass (the caller combines the median and 80 % passes)
	Confidence      string
	Basis           string
	Detail          string
	StartsNow       bool
	WaitsForUnknown bool
}

func simulate(workers []SimWorker, running []SimRun, queue []SimJob, pick func(Dur) float64) map[string]simOut {
	cap := map[string]SimWorker{}
	for _, w := range workers {
		cap[w.ID] = w
	}
	ivs := map[string][]interval{}
	for _, r := range running {
		if _, ok := cap[r.Worker]; !ok {
			continue
		}
		iv := interval{start: 0, cpu: r.CPU, conf: r.Remaining.Conf, basis: r.Remaining.Basis}
		if r.GPU {
			iv.gpu = 1
		}
		if r.Remaining.Known {
			iv.end, iv.endKnown = math.Max(pick(r.Remaining), 0), true
		}
		ivs[r.Worker] = append(ivs[r.Worker], iv)
	}
	res := map[string]simOut{}
	for _, j := range queue {
		needGPU := 0
		if j.GPU {
			needGPU = 1
		}
		dur := math.Inf(1) // an unknown duration is checked as "forever"
		if j.Dur.Known {
			dur = pick(j.Dur)
		}
		bestW, bestT, bestIgnore := "", math.Inf(1), math.Inf(1)
		var bestWIgnore string
		any := false
		for _, wid := range j.Eligible {
			w, ok := cap[wid]
			if !ok || w.CPU < j.CPU || w.GPU < needGPU {
				continue
			}
			any = true
			tAll := earliest(ivs[wid], w, j.CPU, needGPU, dur, true)
			tIgn := earliest(ivs[wid], w, j.CPU, needGPU, dur, false)
			if tAll < bestT {
				bestT, bestW = tAll, wid
			}
			if tIgn < bestIgnore {
				bestIgnore, bestWIgnore = tIgn, wid
			}
		}
		out := simOut{}
		switch {
		case !any:
			out.Detail = "no connected worker that matches its requirements has the slots it needs"
			res[j.ID] = out
			continue
		case math.IsInf(bestIgnore, 1):
			out.Detail = "no worker can ever hold it together with the jobs ahead of it"
			res[j.ID] = out
			continue
		}
		onW := bestW
		if bestT == bestIgnore && !math.IsInf(bestT, 1) {
			out.StartKnown, out.Start = true, bestT
			out.StartsNow = bestT == 0
			out.Confidence, out.Basis = gating(ivs[onW], bestT)
			if out.StartsNow {
				out.Detail = "slots are free now"
			}
		} else {
			// The unknown-length jobs could change the answer: say what we can.
			onW = bestWIgnore
			out.WaitsForUnknown = true
			out.Detail = "it waits for slots held by a job whose runtime cannot be estimated (no history, hint or progress for it)"
		}
		res[j.ID] = out
		// reserve the slots in the timeline: with the known start, or from the earliest possible
		// start with an unknown end when the start itself is unknown
		iv := interval{start: bestIgnore, cpu: j.CPU, gpu: needGPU, conf: j.Dur.Conf, basis: j.Dur.Basis}
		if out.StartKnown {
			iv.start = bestT
		}
		if j.Dur.Known && out.StartKnown {
			iv.end, iv.endKnown = iv.start+pick(j.Dur), true
		}
		ivs[onW] = append(ivs[onW], iv)
	}
	return res
}

// earliest is the first time at or after 0 at which `cpu`/`gpu` slots are free on w for `dur`
// seconds, given the intervals already placed. With includeUnknown the intervals whose end is
// unknown block the slots from their start on; without it they are ignored.
func earliest(ivs []interval, w SimWorker, cpu, gpu int, dur float64, includeUnknown bool) float64 {
	cands := []float64{0}
	for _, iv := range ivs {
		if iv.endKnown {
			cands = append(cands, iv.end)
		}
	}
	sort.Float64s(cands)
	use := func(x float64) (c, g int) {
		for _, iv := range ivs {
			if iv.start > x || (iv.endKnown && iv.end <= x) {
				continue
			}
			if !iv.endKnown && !includeUnknown {
				continue
			}
			c += iv.cpu
			g += iv.gpu
		}
		return
	}
	for _, t := range cands {
		ok := true
		pts := []float64{t}
		for _, iv := range ivs {
			if iv.start > t && iv.start < t+dur && (includeUnknown || iv.endKnown) {
				pts = append(pts, iv.start)
			}
		}
		for _, x := range pts {
			c, g := use(x)
			if c+cpu > w.CPU || g+gpu > w.GPU {
				ok = false
				break
			}
		}
		if ok {
			return t
		}
	}
	return math.Inf(1)
}

// gating is the confidence and basis of the intervals that had to end before a job could start at t
// (none when it starts at once: the slots are simply free).
func gating(ivs []interval, t float64) (conf, basis string) {
	conf, basis = ConfHigh, "slots free now"
	if t == 0 {
		return
	}
	seen := map[string]bool{}
	basis = ""
	for _, iv := range ivs {
		if iv.endKnown && iv.end > 0 && iv.end <= t {
			conf = minConf(conf, iv.conf)
			if iv.basis != "" && !seen[iv.basis] {
				seen[iv.basis] = true
				if basis != "" {
					basis += ", "
				}
				basis += iv.basis
			}
		}
	}
	if basis == "" {
		basis = "estimated runtimes of jobs ahead"
	}
	return
}

func confRank(c string) int {
	switch c {
	case ConfHigh:
		return 2
	case ConfMedium:
		return 1
	}
	return 0
}

// minConf is the lower of two confidences ("" counts as low).
func minConf(a, b string) string {
	if confRank(a) <= confRank(b) {
		if a == "" {
			return ConfLow
		}
		return a
	}
	if b == "" {
		return ConfLow
	}
	return b
}
