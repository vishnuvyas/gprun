package server

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"gpurun/internal/eta"
	"gpurun/internal/pb"
	"gpurun/internal/store"
)

// Runtime estimates on the server (DIST.md section 15): the prior at submit and offer time from the
// run history, the latest live report of a running job, the queue simulation, and the accuracy
// bookkeeping when a job finishes. The history is kept in memory (rebuilt from the store at start)
// so the scheduler never touches the database.

const (
	defaultHistoryKeep = 200
	// liveFreshFor is how long a live report is trusted without a newer one (the worker reports
	// every 10-30 s).
	liveFreshFor = 2 * time.Minute
	// bigRevision: a live revision of the predicted total runtime that is worth an event.
	bigRevision = 0.25
	// maxSimQueue bounds the queue simulation; jobs behind that many get "unknown".
	maxSimQueue = 1000
	// sjfMaxWait: with --sjf-tiebreak, a job that waited this long is no longer overtaken by shorter ones.
	sjfMaxWait = time.Hour

	maxEtaNumeric = 16
	maxEtaName    = 256
)

type etaState struct {
	hs      store.HistoryStore // nil: the backend keeps no history
	keep    int
	recs    map[string][]*store.RunRecord // by package key, oldest first
	samples map[string][]eta.Sample       // same order
	gen     uint64                        // bumped whenever the history changes
}

func (s *Server) initEta() {
	s.eta = &etaState{keep: s.cfg.HistoryKeep, recs: map[string][]*store.RunRecord{}, samples: map[string][]eta.Sample{}}
	if s.eta.keep <= 0 {
		s.eta.keep = defaultHistoryKeep
	}
	hs, ok := s.db.(store.HistoryStore)
	if !ok {
		s.log.Warn("this store keeps no run history: runtime estimates use hints and heuristics only (use the sqlite store for history)", "store", s.cfg.Store)
		return
	}
	s.eta.hs = hs
	runs, err := hs.LoadRuns(s.eta.keep)
	if err != nil {
		s.log.Error("loading run history; estimates will start from an empty history", "err", err)
		return
	}
	for _, r := range runs {
		s.eta.add(r)
	}
}

func recKey(r *store.RunRecord) string { return r.PackageName }

func (e *etaState) add(r *store.RunRecord) {
	k := recKey(r)
	e.recs[k] = append(e.recs[k], r)
	e.samples[k] = append(e.samples[k], sampleOf(r))
	if n := len(e.recs[k]) - e.keep; n > 0 {
		e.recs[k] = append([]*store.RunRecord(nil), e.recs[k][n:]...)
		e.samples[k] = append([]eta.Sample(nil), e.samples[k][n:]...)
	}
	e.gen++
}

func sampleOf(r *store.RunRecord) eta.Sample {
	f := r.Features
	return eta.Sample{Package: r.PackageName, WasmSHA: r.WasmSHA256, Class: r.WorkerClass, UsesGPU: f.GetGpu(),
		InputBytes: float64(r.InputBytes), Numeric: f.GetNumeric(), Seconds: float64(r.ActiveMs) / 1000}
}

// historyKey is the key of a job's package in the history: the manifest name from the features, or
// the package digest for a submitter that sent none.
func historyKey(spec *pb.JobSpec) string {
	if n := spec.GetEta().GetPackageName(); n != "" {
		return n
	}
	return "digest:" + spec.GetPackage().GetDigest()
}

func etaFeaturesOf(spec *pb.JobSpec) eta.Features {
	ef := spec.GetEta()
	f := eta.Features{Package: historyKey(spec), WasmSHA: ef.GetWasmSha256(), UsesGPU: spec.GetRequirements().GetGpu() || ef.GetGpu(),
		InputBytes: float64(ef.GetInputBytes()), Numeric: ef.GetNumeric()}
	if h := ef.GetHint(); h != nil && (h.ExpectedSeconds > 0 || h.FixedSeconds > 0 || h.SecondsPerInputMib > 0) {
		f.Hint = &eta.Hint{ExpectedSeconds: h.ExpectedSeconds, FixedSeconds: h.FixedSeconds, SecondsPerMiB: h.SecondsPerInputMib}
	}
	return f
}

func estimateToPB(e eta.Estimate, class string) *pb.EtaEstimate {
	return &pb.EtaEstimate{Known: e.Known, P50Seconds: e.P50, P80Seconds: e.P80, Basis: e.Basis, NSamples: uint32(e.N),
		Confidence: e.Confidence, Detail: e.Detail, WorkerClass: class}
}

func estimateFromPB(p *pb.EtaEstimate) eta.Estimate {
	if p == nil || !p.Known {
		return eta.Estimate{Basis: eta.BasisNone, Confidence: eta.ConfLow}
	}
	return eta.Estimate{Known: true, P50: p.P50Seconds, P80: p.P80Seconds, Basis: p.Basis, N: int(p.NSamples), Confidence: p.Confidence, Detail: p.Detail, WorkerClass: p.WorkerClass}
}

// finalizeEta completes the submitted features with what the server knows (call before the job is
// stored): input totals from the blob sizes it verified, defaults, and sanity limits. It never fails
// a submit: features are hints, so out-of-range values are dropped, not rejected.
func finalizeEta(spec *pb.JobSpec) {
	ef := spec.Eta
	if ef == nil {
		ef = &pb.EtaFeatures{}
		spec.Eta = ef
	}
	ef.Version = 1
	ef.Gpu = ef.Gpu || spec.GetRequirements().GetGpu()
	if c := spec.GetRequirements().GetCpuSlots(); c > 0 {
		ef.CpuSlots = c
	} else {
		ef.CpuSlots = 1
	}
	ef.PackageName = clip(ef.PackageName, maxEtaName)
	ef.PackageVersion = clip(ef.PackageVersion, maxEtaName)
	ef.WasmSha256 = clip(ef.WasmSha256, 64)
	ef.ArgsHash = clip(ef.ArgsHash, 64)
	if len(ef.GpuImports) > 64 {
		ef.GpuImports = ef.GpuImports[:64]
	}
	for i, n := range ef.GpuImports {
		ef.GpuImports[i] = clip(n, 64)
	}
	if len(ef.Numeric) > maxEtaNumeric {
		keys := make([]string, 0, len(ef.Numeric))
		for k := range ef.Numeric {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys[maxEtaNumeric:] {
			delete(ef.Numeric, k)
		}
	}
	for k, v := range ef.Numeric {
		if len(k) > 64 || math.IsNaN(v) || math.IsInf(v, 0) {
			delete(ef.Numeric, k)
		}
	}
	if h := ef.Hint; h != nil {
		bad := func(v float64) bool { return v < 0 || math.IsNaN(v) || math.IsInf(v, 0) }
		if bad(h.ExpectedSeconds) || bad(h.FixedSeconds) || bad(h.SecondsPerInputMib) {
			ef.Hint = nil
		}
	}
	// Input totals: the server has verified the blob sizes, so they win over the submitter's
	// figures; inputs it cannot size (shared files without a blob) keep the submitter's number.
	var total, lazy, shared uint64
	unknown := uint32(0)
	for _, in := range spec.GetInputs() {
		size := in.GetBlob().GetSize()
		if size == 0 && in.GetBlob() == nil {
			unknown++
			continue
		}
		total += size
		if in.GetLazy() == pb.LazyMode_LAZY_ON && in.GetShared() == nil {
			lazy += size
		}
		if in.GetShared() != nil {
			shared += size
		}
	}
	ef.InputCount = uint32(len(spec.GetInputs()))
	if unknown == 0 || ef.InputBytes < total {
		ef.InputBytes = total
	}
	ef.LazyInputBytes, ef.SharedInputBytes, ef.InputsUnknownSize = lazy, shared, unknown
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// ---- prior ----

// priorLocked is the job's runtime prior on a worker of the given class ("" = not known yet),
// recomputed when the history changed since it was cached.
func (s *Server) priorLocked(j *job, class string) *pb.EtaEstimate {
	if j.prior != nil && j.priorGen == s.eta.gen && j.priorClass == class {
		return j.prior
	}
	f := etaFeaturesOf(j.spec)
	key := f.Package
	var pool []eta.Sample
	if len(s.eta.samples[key]) == 0 {
		for k, ss := range s.eta.samples {
			if k != key {
				pool = append(pool, ss...)
			}
		}
	}
	e := eta.Predict(f, class, s.eta.samples[key], pool)
	if s.eta.hs == nil && e.Basis == eta.BasisHeuristic {
		e.Detail += "; this server's store keeps no run history (sqlite store only)"
	}
	j.prior, j.priorGen, j.priorClass = estimateToPB(e, class), s.eta.gen, class
	return j.prior
}

// workerClassOf is the hardware class a job of this kind would use on a worker with these caps.
func workerClassOf(c *pb.Capabilities, needGPU bool) string {
	if c == nil {
		return ""
	}
	if needGPU && c.GetGpu() != nil {
		return eta.WorkerClass(c.Gpu.Name, "", 0)
	}
	return eta.WorkerClass("", c.GetArch(), int(c.GetTotal().GetCpuCores()))
}

func classOfNode(n *pb.EtaNode, fallback string) string {
	if n == nil {
		return fallback
	}
	return eta.WorkerClass(n.GpuName, n.Arch, int(n.CpuCores))
}

// ---- live progress ----

type etaEvent struct {
	Type       string  `json:"type"`
	Basis      string  `json:"basis"`
	Fraction   float64 `json:"fraction,omitempty"`
	ElapsedS   float64 `json:"elapsed_active_s"`
	RemainingS float64 `json:"remaining_p50_s"`
	TotalS     float64 `json:"predicted_total_s"`
	PrevTotalS float64 `json:"previous_total_s,omitempty"`
	Time       string  `json:"time"`
}

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

// onProgressLocked records a worker's live report for an active job and emits an event when the
// predicted total runtime moved a lot since the last event (or the first usable estimate arrives).
func (s *Server) onProgressLocked(w *worker, p *pb.JobProgress) {
	j := s.ownedLocked(w, p.GetJobId(), p.GetAttempt())
	if j == nil || (j.status != pb.JobStatus_RUNNING && j.status != pb.JobStatus_UPLOADING) {
		return
	}
	if !finite(p.ElapsedActiveS) || !finite(p.RemainingP50S) || !finite(p.RemainingP80S) || !finite(p.Fraction) || !finite(p.PausedS) ||
		p.ElapsedActiveS < 0 || p.RemainingP50S < 0 || p.RemainingP80S < 0 || p.Fraction < 0 || p.Fraction > 1 {
		return
	}
	if len(p.Marks) > 3 {
		p.Marks = p.Marks[:3]
	}
	for _, m := range p.Marks {
		if !finite(m.PredictedTotalSeconds) || m.PredictedTotalSeconds < 0 {
			return
		}
	}
	p.Reported = timestamppb.New(s.now())
	j.live = p
	s.hub.markJob(j.id)
	if p.RemainingKnown {
		total := p.ElapsedActiveS + p.RemainingP50S
		first := j.liveEvBasis == ""
		changed := !first && (p.Basis != j.liveEvBasis || math.Abs(total-j.liveEvTotal) > bigRevision*math.Max(j.liveEvTotal, 1))
		if first || changed {
			ev := etaEvent{Type: "eta_revised", Basis: p.Basis, ElapsedS: round1(p.ElapsedActiveS), RemainingS: round1(p.RemainingP50S),
				TotalS: round1(total), Time: s.now().UTC().Format(time.RFC3339Nano)}
			if p.HasFraction {
				ev.Fraction = math.Round(p.Fraction*1000) / 1000
			}
			if !first {
				ev.PrevTotalS = round1(j.liveEvTotal)
			}
			js, _ := json.Marshal(ev)
			s.appendEventLocked(j, j.attempt, js)
			j.liveEvTotal, j.liveEvBasis = total, p.Basis
		}
	}
	s.persistLocked(j)
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }

// ---- finished runs ----

// etaResultLocked notes what a worker's result says about timing (before the job's final state is
// persisted): the live predictions at 25/50/75 % and the actual active runtime.
func (s *Server) etaResultLocked(j *job, r *pb.JobResult) {
	if len(r.Marks) > 0 {
		if j.live == nil {
			j.live = &pb.JobProgress{JobId: j.id, Attempt: j.attempt}
		}
		j.live.Marks = r.Marks
	}
	active := r.ActiveMs
	if active == 0 {
		active = r.ElapsedMs // an older worker: elapsed includes any paused time
	}
	if active > 0 && finite(float64(active)) {
		j.actualActive = float64(active) / 1000
	}
}

// recordRunLocked turns a successful job into history and accuracy data (call after the job's state
// is final). Only runs that started from scratch count: a resumed attempt only covers the rest of
// the work.
func (s *Server) recordRunLocked(j *job, r *pb.JobResult, w *worker) {
	active := int64(j.actualActive * 1000)
	if j.status != pb.JobStatus_SUCCEEDED || active <= 0 || j.resumedAttempt {
		return
	}
	ef := j.spec.GetEta()
	key := historyKey(j.spec)
	fallback := ""
	if w != nil {
		fallback = workerClassOf(w.caps, j.spec.GetRequirements().GetGpu())
	}
	rec := &store.RunRecord{JobID: j.id, Attempt: j.attempt, PackageName: key, PackageDigest: j.spec.GetPackage().GetDigest(),
		WasmSHA256: ef.GetWasmSha256(), WorkerClass: classOfNode(r.Node, fallback), WorkerName: j.workerName, Features: ef,
		InputBytes: ef.GetInputBytes(), ActiveMs: active, Outcome: "succeeded", StartedAt: j.started, FinishedAt: j.finished}
	if p := j.prior; p != nil && p.Known {
		rec.PriorP50Ms, rec.PriorP80Ms, rec.PriorBasis, rec.PriorN = int64(p.P50Seconds*1000), int64(p.P80Seconds*1000), p.Basis, int(p.NSamples)
	}
	if j.live != nil {
		for _, m := range j.live.Marks {
			for i, f := range []float64{0.25, 0.5, 0.75} {
				if math.Abs(m.Fraction-f) < 1e-6 {
					rec.Live[i] = int64(m.PredictedTotalSeconds * 1000)
				}
			}
		}
	}
	if s.eta.hs != nil {
		if err := s.eta.hs.AddRun(rec, s.eta.keep); err != nil {
			s.log.Error("recording run history", "job", j.id, "err", err)
			return
		}
		s.eta.add(rec)
	}
}

// ---- eta-report ----

func (s *Server) etaReport(req *pb.EtaReportRequest) *pb.EtaReportResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	resp := &pb.EtaReportResponse{}
	if s.eta.hs == nil {
		resp.Note = "this server's store keeps no run history (sqlite store only): there is nothing to report"
		return resp
	}
	var runs []eta.Run
	for k, recs := range s.eta.recs {
		if req.GetPackage() != "" && k != req.Package {
			continue
		}
		for _, r := range recs {
			runs = append(runs, eta.Run{Package: k, Actual: float64(r.ActiveMs) / 1000, PriorP50: float64(r.PriorP50Ms) / 1000,
				PriorP80: float64(r.PriorP80Ms) / 1000, PriorBasis: r.PriorBasis,
				Live: [3]float64{float64(r.Live[0]) / 1000, float64(r.Live[1]) / 1000, float64(r.Live[2]) / 1000}})
		}
	}
	resp.Runs = uint32(len(runs))
	for _, a := range eta.Score(runs) {
		resp.Rows = append(resp.Rows, &pb.EtaReportRow{Package: a.Package, Basis: a.Basis, Stage: a.Stage, N: uint32(a.N), Mape: a.MAPE,
			Bias: a.Bias, HasCoverage: a.HasCoverage, P80Coverage: a.Coverage})
	}
	if len(runs) == 0 {
		resp.Note = "no finished runs in the history yet"
	}
	return resp
}

func (j *jobsSvc) EtaReport(ctx context.Context, req *pb.EtaReportRequest) (*pb.EtaReportResponse, error) {
	return j.s.etaReport(req), nil
}

// ---- queue simulation ----

func confOf(e *pb.EtaEstimate) string {
	if e.GetConfidence() == "" {
		return eta.ConfLow
	}
	return e.Confidence
}

func durOf(e *pb.EtaEstimate, basis string) eta.Dur {
	if !e.GetKnown() {
		return eta.Dur{}
	}
	b := basis
	if b == "" {
		b = e.Basis
	}
	return eta.Dur{Known: true, P50: e.P50Seconds, P80: e.P80Seconds, Conf: confOf(e), Basis: b}
}

// remainingOfLocked is what is left of a job that holds slots on a connected worker.
func (s *Server) remainingOfLocked(j *job, now time.Time) eta.Dur {
	switch {
	case effStatus(j) == pb.JobStatus_PAUSING || effStatus(j) == pb.JobStatus_PAUSED:
		return eta.Dur{} // a paused job does not progress until someone resumes it
	case j.status == pb.JobStatus_UPLOADING:
		return eta.Dur{Known: true, Conf: eta.ConfMedium, Basis: "uploading"}
	case j.status == pb.JobStatus_OFFERED || j.status == pb.JobStatus_STAGING:
		return durOf(s.priorLocked(j, j.priorClass), "")
	}
	if l := j.live; l != nil && l.RemainingKnown && l.Reported != nil {
		if age := now.Sub(l.Reported.AsTime()); age >= 0 && age < liveFreshFor {
			conf := eta.ConfMedium
			if l.Basis == eta.LiveProgress && l.HasFraction && l.Fraction >= 0.25 {
				conf = eta.ConfHigh
			} else if l.Basis == eta.LivePrior {
				conf = confOf(j.prior)
			}
			a := age.Seconds()
			return eta.Dur{Known: true, P50: math.Max(l.RemainingP50S-a, 0), P80: math.Max(l.RemainingP80S-a, 0), Conf: conf, Basis: "live " + l.Basis}
		}
	}
	elapsed := 0.0
	if !j.started.IsZero() {
		elapsed = now.Sub(j.started).Seconds()
	}
	p := estimateFromPB(s.priorLocked(j, j.priorClass))
	p50, p80, ok := eta.PriorRemaining(p, elapsed)
	if !ok {
		return eta.Dur{}
	}
	return eta.Dur{Known: true, P50: p50, P80: p80, Conf: p.Confidence, Basis: "prior " + p.Basis}
}

// queueOrderLocked is the order the scheduler walks the queue in: the FIFO-by-priority order of
// s.queue, or with --sjf-tiebreak the same order except that, among jobs of equal priority, ones
// with a shorter prior runtime come first (jobs with no prior stay in FIFO order behind the known
// ones, and a job that waited more than sjfMaxWait is not overtaken any more).
func (s *Server) queueOrderLocked() []*job {
	if !s.cfg.SJFTiebreak || len(s.queue) < 2 {
		return s.queue
	}
	now := s.now()
	type keyed struct {
		j     *job
		aged  bool
		known bool
		p50   float64
		idx   int
	}
	ks := make([]keyed, len(s.queue))
	for i, j := range s.queue {
		p := s.priorLocked(j, "")
		ks[i] = keyed{j, now.Sub(j.created) > sjfMaxWait, p.GetKnown(), p.GetP50Seconds(), i}
	}
	sort.SliceStable(ks, func(a, b int) bool {
		x, y := ks[a], ks[b]
		if x.j.priority != y.j.priority {
			return x.j.priority > y.j.priority
		}
		if x.aged != y.aged {
			return x.aged
		}
		if x.aged { // both aged: plain FIFO
			return x.idx < y.idx
		}
		if x.known != y.known {
			return x.known
		}
		if x.known && x.p50 != y.p50 {
			return x.p50 < y.p50
		}
		return x.idx < y.idx
	})
	out := make([]*job, len(ks))
	for i, k := range ks {
		out[i] = k.j
	}
	return out
}

// queueEtasLocked simulates the queue and returns an estimate per queued job.
func (s *Server) queueEtasLocked() map[*job]*pb.QueueEta {
	order := s.queueOrderLocked()
	if len(order) == 0 {
		return nil
	}
	now := s.now()
	var sws []eta.SimWorker
	var live []*worker
	var run []eta.SimRun
	for _, w := range s.workers {
		if w.sess == nil || w.draining || w.caps == nil {
			continue
		}
		c, g := w.slotTotals()
		sws = append(sws, eta.SimWorker{ID: w.id, CPU: c, GPU: g})
		live = append(live, w)
	}
	sort.Slice(live, func(a, b int) bool { return live[a].id < live[b].id })
	sort.Slice(sws, func(a, b int) bool { return sws[a].ID < sws[b].ID })
	for _, w := range live {
		for _, j := range w.running {
			c, g := jobNeed(j)
			run = append(run, eta.SimRun{Worker: w.id, CPU: c, GPU: g, Remaining: s.remainingOfLocked(j, now)})
		}
	}
	var q []eta.SimJob
	for i, j := range order {
		if i >= maxSimQueue {
			break
		}
		c, g := jobNeed(j)
		sj := eta.SimJob{ID: j.id, CPU: c, GPU: g, Dur: durOf(s.priorLocked(j, ""), "")}
		var el []*worker
		for _, w := range live {
			if matches(j, w) && (len(s.sharesFor(j).need) == 0 || hasShares(w, s.sharesFor(j).need)) {
				el = append(el, w)
			}
		}
		sort.SliceStable(el, func(a, b int) bool { return s.better(j, el[a], el[b]) })
		for _, w := range el {
			sj.Eligible = append(sj.Eligible, w.id)
		}
		q = append(q, sj)
	}
	res := eta.SimulateQueue(sws, run, q)
	out := make(map[*job]*pb.QueueEta, len(order))
	for _, j := range order {
		r, ok := res[j.id]
		qe := &pb.QueueEta{Computed: timestamppb.New(now)}
		switch {
		case !ok:
			qe.Detail = fmt.Sprintf("not simulated: more than %d jobs are queued", maxSimQueue)
		case !r.StartKnown:
			qe.Detail = r.Detail
		default:
			qe.Known = true
			qe.StartP50S, qe.StartP80S = r.Start50, r.Start80
			qe.FinishKnown = r.FinishKnown
			qe.FinishP50S, qe.FinishP80S = r.Finish50, r.Finish80
			qe.Confidence, qe.Basis = r.Confidence, r.Basis
			qe.Detail = "simulated from the queue order (priority, then FIFO), slot needs and the runtime estimates of running and queued jobs; jobs submitted or finishing meanwhile change it"
			if r.StartsNow {
				qe.Detail = "slots are free now; the scheduler offers the job momentarily"
			}
			if !r.FinishKnown {
				qe.Detail += "; its own runtime cannot be estimated, so there is no finish time"
			}
		}
		out[j] = qe
	}
	return out
}
