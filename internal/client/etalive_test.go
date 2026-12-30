package client

import (
	"math"
	"testing"
	"time"

	"gpurun/internal/pb"
)

func (s *srvSession) offerWithPrior(id string, attempt uint32, spec *pb.JobSpec, prior *pb.EtaEstimate) {
	s.send(&pb.ServerMessage{Msg: &pb.ServerMessage_Offer{Offer: &pb.JobOffer{JobId: id, Attempt: attempt, Spec: spec, EtaPrior: prior}}})
}

func (s *srvSession) progressOf(id string) []*pb.JobProgress {
	var out []*pb.JobProgress
	for _, m := range s.filter(func(m *pb.WorkerMessage) bool { return m.GetProgress().GetJobId() == id }) {
		out = append(out, m.GetProgress())
	}
	return out
}

// A guest with real progress: the first report carries the prior, later ones follow the guest's
// rate, and the result reports the active time, the hardware and the predictions at 25/50/75 %.
func TestLiveEtaReportsFollowGuestProgress(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	startWorker(t, f, func(c *Config) { c.ProgressInterval = 60 * time.Millisecond })
	ss := f.waitSession(t)
	prior := &pb.EtaEstimate{Known: true, P50Seconds: 4, P80Seconds: 6, Basis: "history-regression", Confidence: "medium", NSamples: 9}
	ss.offerWithPrior("e1", 1, f.spec(t, []string{"steps", "24", "100"}, nil, nil), prior)
	res := ss.waitResult(t, "e1")
	if res.Reason != "ok" {
		t.Fatalf("%+v", res)
	}
	ps := ss.progressOf("e1")
	if len(ps) < 5 {
		t.Fatalf("only %d progress reports for a 2.4 s run at a 60 ms interval", len(ps))
	}
	first := ps[0]
	if first.Basis != "prior" || !first.RemainingKnown || first.RemainingP50S < 3.4 || first.RemainingP50S > 4 || first.HasFraction {
		t.Errorf("the first report is the prior alone: %+v", first)
	}
	var sawProgress bool
	prevFrac := -1.0
	for _, p := range ps {
		if p.Attempt != 1 || p.ElapsedActiveS < 0 || p.Fraction < prevFrac-1e-9 {
			t.Errorf("bad report %+v (prev fraction %v)", p, prevFrac)
		}
		prevFrac = math.Max(prevFrac, p.Fraction)
		if p.Basis == "progress" || p.Basis == "blend" {
			sawProgress = true
		}
	}
	if !sawProgress {
		t.Error("never moved off the prior although the guest reports progress")
	}
	// late in the run the guest's rate dominates the pessimistic prior
	var late *pb.JobProgress
	for _, p := range ps {
		if p.Fraction >= 0.6 && p.Fraction < 1 {
			late = p
			break
		}
	}
	if late == nil {
		t.Fatalf("no report at >= 60 %%: %+v", ps)
	}
	if late.RemainingP50S > 3 || late.RemainingP50S <= 0 {
		t.Errorf("at %.0f %% the remaining time should be a second or two, not the prior's %v: %+v", late.Fraction*100, prior.P50Seconds, late)
	}
	if res.ActiveMs < 2300 || res.ActiveMs > 4500 || res.ActiveMs > res.ElapsedMs { // elapsed also holds the (cold-cache) compile
		t.Errorf("active %d elapsed %d", res.ActiveMs, res.ElapsedMs)
	}
	if res.Node == nil || res.Node.CpuCores == 0 || res.Node.Arch == "" || res.Node.GpuName == "" {
		t.Errorf("node features: %+v", res.Node)
	}
	if len(res.Marks) != 3 || res.Marks[0].Fraction != 0.25 || res.Marks[2].Fraction != 0.75 {
		t.Fatalf("marks %+v", res.Marks)
	}
	for _, m := range res.Marks {
		if m.PredictedTotalSeconds < 1.2 || m.PredictedTotalSeconds > 6 {
			t.Errorf("a 2.4 s run predicted to take %.2f s at %.0f %%", m.PredictedTotalSeconds, m.Fraction*100)
		}
	}
}

// Paused time is not run time: the active clock stands still while the guest is blocked, the
// reports during the pause do not advance it, and the result's active_ms excludes the pause.
func TestLiveEtaExcludesPausedTime(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	startWorker(t, f, func(c *Config) { c.ProgressInterval = 100 * time.Millisecond })
	ss := f.waitSession(t)
	ss.offerWithPrior("e2", 1, f.spec(t, []string{"steps", "30", "100"}, nil, nil), &pb.EtaEstimate{Known: true, P50Seconds: 3, P80Seconds: 5, Basis: "heuristic"})
	ss.waitPhase(t, "e2", pb.JobPhase_PHASE_RUNNING)
	eventually(t, 10*time.Second, "some progress", func() bool {
		ps := ss.progressOf("e2")
		return len(ps) > 0 && ps[len(ps)-1].Fraction > 0.1
	})
	ss.pauseJob("e2", 1, 0)
	ss.waitPhase(t, "e2", pb.JobPhase_PHASE_PAUSED)
	time.Sleep(2 * time.Second)
	ss.resumeJob("e2", 1)
	res := ss.waitResult(t, "e2")
	if res.Reason != "ok" {
		t.Fatalf("%+v", res)
	}
	if paused := res.ElapsedMs - res.ActiveMs; paused < 1700 {
		t.Errorf("elapsed %d active %d: the 2 s pause is still counted as run time", res.ElapsedMs, res.ActiveMs)
	}
	if res.ActiveMs < 2800 || res.ActiveMs > 4500 {
		t.Errorf("a 3 s guest took %d ms of active time", res.ActiveMs)
	}
	// reports sent while paused: elapsed_active_s frozen, paused_s growing, remaining not shrinking
	var during []*pb.JobProgress
	for _, p := range ss.progressOf("e2") {
		if p.PausedS > 0.5 {
			during = append(during, p)
		}
	}
	if len(during) < 3 {
		t.Fatalf("expected several reports during the pause, got %d", len(during))
	}
	frozen := during[0]
	for _, p := range during {
		if p.PausedS > frozen.PausedS+0.3 && p.PausedS < 1.9 { // still inside the pause
			if math.Abs(p.ElapsedActiveS-frozen.ElapsedActiveS) > 0.15 {
				t.Errorf("active time moved during the pause: %.2f -> %.2f (paused %.2f)", frozen.ElapsedActiveS, p.ElapsedActiveS, p.PausedS)
			}
			if p.RemainingP50S < frozen.RemainingP50S-0.15 {
				t.Errorf("remaining time shrank during the pause: %.2f -> %.2f", frozen.RemainingP50S, p.RemainingP50S)
			}
		}
	}
}

// A guest that only calls heartbeat(i, 0) has no fraction: the report stays on the prior and counts
// down with active time; without a prior it says it does not know.
func TestLiveEtaWithoutProgressUsesPriorOrAdmitsUnknown(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	startWorker(t, f, func(c *Config) { c.ProgressInterval = 50 * time.Millisecond })
	ss := f.waitSession(t)
	ss.offerWithPrior("e3", 1, f.spec(t, []string{"sleep", "600"}, nil, nil), &pb.EtaEstimate{Known: true, P50Seconds: 20, P80Seconds: 30, Basis: "hint"})
	ss.waitResult(t, "e3")
	ss.offer("e4", 1, f.spec(t, []string{"sleep", "600"}, nil, nil))
	ss.waitResult(t, "e4")
	ps := ss.progressOf("e3")
	if len(ps) < 3 {
		t.Fatalf("%d reports", len(ps))
	}
	for _, p := range ps {
		if p.HasFraction || p.Basis != "prior" || !p.RemainingKnown {
			t.Errorf("%+v", p)
		}
	}
	if ps[len(ps)-1].RemainingP50S >= ps[0].RemainingP50S {
		t.Errorf("the prior must count down with active time: %v -> %v", ps[0].RemainingP50S, ps[len(ps)-1].RemainingP50S)
	}
	for _, p := range ss.progressOf("e4") {
		if p.RemainingKnown || p.RemainingP50S != 0 {
			t.Errorf("no prior and no progress: remaining must be unknown, got %+v", p)
		}
	}
}
