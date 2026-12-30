package eta

import (
	"math"
	"sync"
	"time"
)

// Live basis values.
const (
	LiveProgress = "progress"
	LivePrior    = "prior"
	LiveBlend    = "blend"
)

// Mark is the live prediction made when a run first reached a progress fraction.
type Mark struct {
	Fraction       float64
	PredictedTotal float64 // active seconds so far + the estimated remaining seconds at that moment
}

// Progress is a snapshot of the live ETA of a running job.
type Progress struct {
	ElapsedActive  float64 // seconds the guest has actually run (paused time excluded)
	HasFraction    bool
	Fraction       float64
	Step, Total    int64
	RemainingKnown bool
	RemainingP50   float64
	RemainingP80   float64
	Basis          string // progress | prior | blend
	Marks          []Mark
}

// blendHalfAt is the progress fraction at which the live rate and the prior weigh the same.
const blendHalfAt = 0.05

// markFractions are the progress points at which the prediction is recorded for accuracy tracking.
var markFractions = [3]float64{0.25, 0.5, 0.75}

// Live turns the guest's heartbeat(step, total) calls into a remaining-time estimate.
//
// Time is always ACTIVE time: the caller passes elapsed time of the run on a monotonic clock minus
// the time the guest spent paused, so a pause neither lowers the measured rate nor eats into the
// prior. The step rate is an exponentially weighted moving average over the recent advances
// (time-constant Tau), which follows a guest that slows down or speeds up; a guest that has not
// advanced for much longer than its usual step is read as slowing down, not as finished. While few
// steps are done the estimate leans on the prior (the weight of the live rate is f/(f+0.05): 50 % at
// 5 % progress, 83 % at 25 %, 91 % at 50 %); with no prior it is the live rate alone.
type Live struct {
	// Tau is the EWMA time constant in active seconds (default 60).
	Tau float64

	mu       sync.Mutex
	prior    Estimate
	have     bool    // a baseline observation exists
	lastT    float64 // active time of the last advance
	lastF    float64
	dF       float64 // size of the last advance
	rate     float64 // fraction per active second
	haveRate bool
	lrMean   float64 // EWMA of log(rate observations) and its variance, for the interval
	lrVar    float64
	step     int64
	total    int64
	marks    [3]*Mark
}

// NewLive starts tracking a run whose whole-run prior is prior (may be unknown).
func NewLive(prior Estimate) *Live { return &Live{Tau: 60, prior: prior} }

// Observe feeds one guest heartbeat made at active time `active`.
func (l *Live) Observe(active time.Duration, step, total int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	t := active.Seconds()
	l.step, l.total = step, total
	if total <= 0 || step < 0 {
		return // indeterminate progress (heartbeat(i, 0)): nothing to measure
	}
	f := math.Min(1, float64(step)/float64(total))
	switch {
	case !l.have:
		l.have, l.lastT, l.lastF = true, t, f
	case f < l.lastF-1e-12: // the guest restarted its counter: measure afresh
		l.lastT, l.lastF, l.haveRate, l.dF = t, f, false, 0
	case f > l.lastF+1e-12 && t > l.lastT:
		dt := t - l.lastT
		inst := (f - l.lastF) / dt
		if !l.haveRate {
			l.rate, l.haveRate = inst, true
			l.lrMean, l.lrVar = math.Log(inst), 0
		} else {
			tau := l.Tau
			if tau <= 0 {
				tau = 60
			}
			a := 1 - math.Exp(-dt/tau)
			l.rate += a * (inst - l.rate)
			d := math.Log(inst) - l.lrMean
			l.lrMean += a * d
			l.lrVar = (1 - a) * (l.lrVar + a*d*d)
		}
		l.dF = f - l.lastF
		l.lastT, l.lastF = t, f
	}
	// record the prediction the first time each mark is passed
	if l.have {
		for i, mf := range markFractions {
			if l.marks[i] == nil && l.lastF >= mf {
				if p := l.snapshotLocked(t); p.RemainingKnown {
					l.marks[i] = &Mark{Fraction: mf, PredictedTotal: t + p.RemainingP50}
				}
			}
		}
	}
}

// Snapshot is the estimate at active time `active`.
func (l *Live) Snapshot(active time.Duration) Progress {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.snapshotLocked(active.Seconds())
}

// PriorRemaining is what is left of the prior after `active` seconds of running. Past the median it
// shifts to the 80 % bound (half of what is left of it), and past that it gives up: a prior the run
// has outlived says nothing about the rest.
func PriorRemaining(prior Estimate, active float64) (p50, p80 float64, ok bool) {
	if !prior.Known {
		return 0, 0, false
	}
	switch {
	case active < prior.P50:
		return prior.P50 - active, math.Max(prior.P80-active, prior.P50-active), true
	case active < prior.P80:
		left := prior.P80 - active
		return left / 2, left, true
	}
	return 0, 0, false
}

func (l *Live) snapshotLocked(t float64) Progress {
	p := Progress{ElapsedActive: t, Step: l.step, Total: l.total}
	if l.have {
		p.HasFraction, p.Fraction = true, l.lastF
	}
	for _, m := range l.marks {
		if m != nil {
			p.Marks = append(p.Marks, *m)
		}
	}
	priorP50, priorP80, priorOK := PriorRemaining(l.prior, t)
	if !l.haveRate || l.lastF >= 1 {
		if l.have && l.lastF >= 1 {
			p.RemainingKnown, p.Basis = true, LiveProgress
			return p
		}
		if priorOK {
			p.RemainingKnown, p.RemainingP50, p.RemainingP80, p.Basis = true, priorP50, priorP80, LivePrior
		}
		return p
	}
	s := math.Max(t-l.lastT, 0)
	rate := l.rate
	if s > 0 && l.dF > 0 {
		// no advance for s seconds: the rate over the current step is at most one granule per s
		rate = math.Min(rate, l.dF/s)
	}
	liveP50 := math.Max((1-l.lastF)/rate-s, 0)
	sigma := math.Max(0.1, math.Sqrt(l.lrVar))
	liveP80 := liveP50 * math.Exp(0.8416*sigma)
	w := l.lastF / (l.lastF + blendHalfAt)
	if !priorOK {
		w = 1
	}
	p.RemainingKnown = true
	p.RemainingP50 = w*liveP50 + (1-w)*priorP50
	p.RemainingP80 = math.Max(w*liveP80+(1-w)*priorP80, p.RemainingP50)
	switch {
	case w >= 0.9:
		p.Basis = LiveProgress
	case w <= 0.1:
		p.Basis = LivePrior
	default:
		p.Basis = LiveBlend
	}
	return p
}
