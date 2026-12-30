package client

import (
	"math"
	"sync"
	"sync/atomic"
	"time"

	"gpurun/internal/ctl"
	"gpurun/internal/eta"
	"gpurun/internal/pb"
)

// Live ETA of a running job (DIST.md section 15). The guest's heartbeat(step, total) calls feed an
// eta.Live that works on ACTIVE time (monotonic run time minus the time the guest spent paused); a
// reporter goroutine sends a JobProgress to the server every progress interval (default 15 s) and
// at once when the run starts or is paused/resumed. The prior from the offer carries the estimate
// while few steps are done.

const defaultProgressInterval = 15 * time.Second

// etaTracker is the per-job live ETA state.
type etaTracker struct {
	j     *job
	live  *eta.Live
	begun atomic.Pointer[time.Time] // when the guest started running (after compilation); nil before
	every time.Duration

	kick chan struct{}
	stop chan struct{}
	done chan struct{}
	once sync.Once
}

func priorFromOffer(p *pb.EtaEstimate) eta.Estimate {
	if p == nil || !p.Known || p.P50Seconds <= 0 {
		return eta.Estimate{Basis: eta.BasisNone, Confidence: eta.ConfLow}
	}
	return eta.Estimate{Known: true, P50: p.P50Seconds, P80: math.Max(p.P80Seconds, p.P50Seconds), Basis: p.Basis, N: int(p.NSamples), Confidence: p.Confidence}
}

// startEta begins tracking job j and returns the tracker. The caller passes tr.observe as the
// runner's progress callback, tr.guestStarted as its guest-start callback and calls tr.finish when
// the run ends. Active time starts at guestStarted: module compilation is not run time.
func (w *worker) startEta(j *job) *etaTracker {
	every := w.cfg.ProgressInterval
	if every <= 0 {
		every = defaultProgressInterval
	}
	tr := &etaTracker{j: j, live: eta.NewLive(priorFromOffer(j.prior)), every: every,
		kick: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{})}
	j.ctl.Subscribe(func(e ctl.Event) {
		switch e.Kind {
		case ctl.EvPaused, ctl.EvResumed, ctl.EvPauseCanceled:
			select {
			case tr.kick <- struct{}{}:
			default:
			}
		}
	})
	go tr.loop(w)
	return tr
}

// active is the time the guest has actually been running: monotonic time since start without the
// time spent paused.
func (t *etaTracker) active() time.Duration {
	b := t.begun.Load()
	if b == nil {
		return 0
	}
	d := time.Since(*b) - t.j.ctl.PausedTotal()
	if d < 0 {
		d = 0
	}
	return d
}

// guestStarted is the runner's callback for the moment the guest begins to run.
func (t *etaTracker) guestStarted() {
	now := time.Now()
	t.begun.Store(&now)
}

// observe is the runner's progress callback (guest goroutine).
func (t *etaTracker) observe(step, total int64) { t.live.Observe(t.active(), step, total) }

func (t *etaTracker) progress() *pb.JobProgress {
	a := t.active()
	s := t.live.Snapshot(a)
	p := &pb.JobProgress{
		JobId: t.j.key.id, Attempt: t.j.key.attempt, ElapsedActiveS: s.ElapsedActive, HasFraction: s.HasFraction, Fraction: s.Fraction,
		RemainingKnown: s.RemainingKnown, RemainingP50S: s.RemainingP50, RemainingP80S: s.RemainingP80, Basis: s.Basis,
		Step: s.Step, Total: s.Total, PausedS: t.j.ctl.PausedTotal().Seconds(),
	}
	for _, m := range s.Marks {
		p.Marks = append(p.Marks, &pb.EtaMark{Fraction: m.Fraction, PredictedTotalSeconds: m.PredictedTotal})
	}
	return p
}

func (t *etaTracker) loop(w *worker) {
	defer close(t.done)
	tick := time.NewTicker(t.every)
	defer tick.Stop()
	send := func() {
		if s := w.currentSession(); s != nil {
			s.trySend(&pb.WorkerMessage{Msg: &pb.WorkerMessage_Progress{Progress: t.progress()}})
		}
	}
	send() // the run starts: the server learns the prior-based estimate at once
	for {
		select {
		case <-t.stop:
			return
		case <-tick.C:
			send()
		case <-t.kick:
			send()
		}
	}
}

// finish stops the reporter and returns the final snapshot: active run time, the predictions made at
// 25/50/75 % progress, for the job's result.
func (t *etaTracker) finish() (active time.Duration, marks []*pb.EtaMark) {
	t.once.Do(func() { close(t.stop) })
	<-t.done
	active = t.active()
	for _, m := range t.live.Snapshot(active).Marks {
		marks = append(marks, &pb.EtaMark{Fraction: m.Fraction, PredictedTotalSeconds: m.PredictedTotal})
	}
	return active, marks
}

// etaNode is what the result tells the server about the hardware the run used.
func (w *worker) etaNode(j *job) *pb.EtaNode {
	c := w.static()
	n := &pb.EtaNode{CpuCores: c.GetTotal().GetCpuCores(), Arch: c.GetArch(), Os: c.GetOs()}
	if j.alloc != nil && j.alloc.HasGPU() {
		g := w.gpuInfo[j.alloc.GPUSlot()].Info
		n.GpuName, n.GpuDeviceType = g.Name, g.DeviceType
	}
	return n
}
