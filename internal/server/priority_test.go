package server

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"gpurun/internal/pb"
)

func withPrio(p int32, more ...func(*pb.JobSpec)) func(*pb.JobSpec) {
	return func(s *pb.JobSpec) {
		s.Priority = p
		for _, m := range more {
			m(s)
		}
	}
}

func (e *env) setPrio(id string, mode pb.PriorityMode, v int32) *pb.SetPriorityResponse {
	e.t.Helper()
	r, err := e.jobs.SetPriority(context.Background(), &pb.SetPriorityRequest{JobId: id, Mode: mode, Value: v})
	if err != nil {
		e.t.Fatalf("set priority %s: %v", id, err)
	}
	return r
}

func (e *env) qpos(id string) uint32 { return e.get(id).QueuePosition }

// queueOrder returns the queued job ids ordered by their reported queue position.
func (e *env) queueOrder() []string {
	e.t.Helper()
	r, err := e.jobs.List(context.Background(), &pb.ListRequest{Statuses: []pb.JobStatus{pb.JobStatus_QUEUED}, Limit: 1000})
	if err != nil {
		e.t.Fatal(err)
	}
	jobs := r.Jobs
	sort.Slice(jobs, func(a, b int) bool { return jobs[a].QueuePosition < jobs[b].QueuePosition })
	var out []string
	for i, j := range jobs {
		if j.QueuePosition != uint32(i+1) {
			e.t.Fatalf("queue positions are not 1..n: %d at index %d", j.QueuePosition, i)
		}
		out = append(out, j.JobId)
	}
	return out
}

func sameIDs(t *testing.T, what string, got, want []string) {
	t.Helper()
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("%s:\n got %v\nwant %v", what, got, want)
	}
}

func priorityEvents(evs []*pb.JobEvent) []priorityEvent {
	var out []priorityEvent
	for _, ev := range evs {
		var p priorityEvent
		if json.Unmarshal(ev.Json, &p) == nil && p.Type == "priority_changed" {
			out = append(out, p)
		}
	}
	return out
}

// Higher priority first, FIFO among equals, and a worker that connects later gets them in that order.
func TestPriorityQueueOrder(t *testing.T) {
	e := newEnv(t, nil)
	prios := []int32{0, 5, 0, 5, -1, 100, 0}
	var ids []string
	for _, p := range prios {
		ids = append(ids, e.submit(withPrio(p)))
	}
	want := []string{ids[5], ids[1], ids[3], ids[0], ids[2], ids[6], ids[4]}
	sameIDs(t, "queue", e.queueOrder(), want)
	for i, id := range want {
		if e.qpos(id) != uint32(i+1) {
			t.Fatalf("%s position %d", id, e.qpos(id))
		}
	}
	if ji := e.get(ids[1]); ji.Priority != 5 || ji.Spec.Priority != 5 {
		t.Fatalf("priority not reported: %d/%d", ji.Priority, ji.Spec.Priority)
	}
	w := e.connect("w", slotCaps(1, 0), nil)
	for _, id := range want {
		o := w.offer()
		if o.JobId != id {
			t.Fatalf("offered %s, want %s", o.JobId, id)
		}
		w.finish(o)
	}
}

func TestSetPriorityReordersAndRecordsEvents(t *testing.T) {
	e := newEnv(t, nil)
	a := e.submit(nil)
	b := e.submit(nil)
	c := e.submit(nil)
	d := e.submit(withPrio(3))
	sameIDs(t, "initial", e.queueOrder(), []string{d, a, b, c})

	r := e.setPrio(c, pb.PriorityMode_PRIORITY_SET, 10)
	if r.OldPriority != 0 || r.NewPriority != 10 || r.QueuePosition != 1 || r.Status != pb.JobStatus_QUEUED {
		t.Fatalf("%v", r)
	}
	sameIDs(t, "after set", e.queueOrder(), []string{c, d, a, b})
	r = e.setPrio(b, pb.PriorityMode_PRIORITY_ADD, 4) // 0 -> 4: above d(3), below c(10)
	if r.NewPriority != 4 || r.QueuePosition != 2 {
		t.Fatalf("%v", r)
	}
	sameIDs(t, "after add", e.queueOrder(), []string{c, b, d, a})
	e.setPrio(c, pb.PriorityMode_PRIORITY_ADD, -20)
	sameIDs(t, "after negative add", e.queueOrder(), []string{b, d, a, c})
	if got := e.get(c).Priority; got != -10 {
		t.Fatalf("%d", got)
	}
	// top: one above the highest of the OTHER queued jobs; bottom: one below the lowest
	r = e.setPrio(a, pb.PriorityMode_PRIORITY_TOP, 0)
	if r.NewPriority != 5 || r.QueuePosition != 1 {
		t.Fatalf("top: %v", r)
	}
	r = e.setPrio(a, pb.PriorityMode_PRIORITY_TOP, 0) // already first: unchanged, no event
	if r.NewPriority != 5 || r.OldPriority != 5 {
		t.Fatalf("top again: %v", r)
	}
	r = e.setPrio(b, pb.PriorityMode_PRIORITY_BOTTOM, 0)
	if r.NewPriority != -11 || r.QueuePosition != 4 {
		t.Fatalf("bottom: %v", r)
	}
	sameIDs(t, "final", e.queueOrder(), []string{a, d, c, b})
	// setting the value it already has is a no-op
	e.setPrio(d, pb.PriorityMode_PRIORITY_SET, 3)

	evs := priorityEvents(e.watch(a, 0, false))
	if len(evs) != 1 || evs[0].Old != 0 || evs[0].New != 5 || evs[0].Status != "QUEUED" {
		t.Fatalf("events of a: %+v", evs)
	}
	if evs := priorityEvents(e.watch(c, 0, false)); len(evs) != 2 || evs[0].New != 10 || evs[1].New != -10 {
		t.Fatalf("history of c: %+v", evs)
	}
	if evs := priorityEvents(e.watch(d, 0, false)); len(evs) != 0 {
		t.Fatalf("a no-op must not leave an event: %+v", evs)
	}
	checkGapless(t, e.watch(c, 0, false), 0)

	// extremes saturate instead of wrapping
	e.setPrio(a, pb.PriorityMode_PRIORITY_SET, math.MaxInt32)
	if r := e.setPrio(a, pb.PriorityMode_PRIORITY_ADD, 100); r.NewPriority != math.MaxInt32 {
		t.Fatalf("%v", r)
	}
	e.setPrio(b, pb.PriorityMode_PRIORITY_SET, math.MinInt32)
	if r := e.setPrio(b, pb.PriorityMode_PRIORITY_ADD, -100); r.NewPriority != math.MinInt32 {
		t.Fatalf("%v", r)
	}
	if r := e.setPrio(c, pb.PriorityMode_PRIORITY_BOTTOM, 0); r.NewPriority != math.MinInt32 {
		t.Fatalf("bottom saturates: %v", r)
	}

	// errors
	if _, err := e.jobs.SetPriority(context.Background(), &pb.SetPriorityRequest{JobId: "nope"}); status.Code(err) != codes.NotFound {
		t.Fatalf("%v", err)
	}
	if _, err := e.jobs.SetPriority(context.Background(), &pb.SetPriorityRequest{JobId: a, Mode: 99}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("%v", err)
	}
	if _, err := e.jobs.Cancel(context.Background(), &pb.JobRef{JobId: d}); err != nil {
		t.Fatal(err)
	}
	_, err := e.jobs.SetPriority(context.Background(), &pb.SetPriorityRequest{JobId: d, Value: 1})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "finished") {
		t.Fatalf("finished job: %v", err)
	}
}

// A running job keeps running; the new priority is only what it is queued with if it is re-queued.
func TestSetPriorityOnRunningJobAppliesOnRequeue(t *testing.T) {
	e := newEnv(t, nil)
	w1 := e.connect("w1", slotCaps(1, 0), nil)
	j := e.submit(nil)
	o := w1.offer() // OFFERED, never acknowledged
	q1 := e.submit(nil)
	q2 := e.submit(nil)
	sameIDs(t, "queue", e.queueOrder(), []string{q1, q2})
	r := e.setPrio(j, pb.PriorityMode_PRIORITY_SET, -5)
	if r.Status != pb.JobStatus_OFFERED || r.QueuePosition != 0 || r.OldPriority != 0 || r.NewPriority != -5 {
		t.Fatalf("%v", r)
	}
	if ji := e.get(j); ji.Status != pb.JobStatus_OFFERED || ji.Priority != -5 {
		t.Fatalf("%v", ji)
	}
	sameIDs(t, "queue unchanged", e.queueOrder(), []string{q1, q2})
	evs := priorityEvents(e.watch(j, 0, false))
	if len(evs) != 1 || evs[0].Status != "OFFERED" {
		t.Fatalf("%+v", evs)
	}
	_ = o
	w1.drop() // session lost while OFFERED: back to the queue, behind the jobs that now outrank it
	e.waitStatus(j, pb.JobStatus_QUEUED)
	sameIDs(t, "requeued behind", e.queueOrder(), []string{q1, q2, j})
	if got := e.get(j).QueueReason; !strings.Contains(got, "higher-priority") {
		t.Fatalf("reason does not mention priority: %q", got)
	}
}

func TestQueueReasonMentionsHigherPriorityJobs(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w", slotCaps(1, 0), nil)
	busy := e.submit(nil)
	w.run(w.offer())
	hi := e.submit(withPrio(9))
	lo := e.submit(nil)
	_ = busy
	if r := e.get(hi).QueueReason; !strings.Contains(r, "waiting for 1 free cpu slots") || strings.Contains(r, "higher-priority") {
		t.Fatalf("top job: %q", r)
	}
	r := e.get(lo).QueueReason
	if !strings.Contains(r, "1 higher-priority job(s) ahead") || !strings.Contains(r, "queue position 2, priority 0") {
		t.Fatalf("lower job: %q", r)
	}
	e.setPrio(lo, pb.PriorityMode_PRIORITY_TOP, 0)
	if r := e.get(lo).QueueReason; strings.Contains(r, "higher-priority") {
		t.Fatalf("after top: %q", r)
	}
	if r := e.get(hi).QueueReason; !strings.Contains(r, "higher-priority") {
		t.Fatalf("the former top job is now behind: %q", r)
	}
}

// The multi-slot reservation rule works on the priority order: a blocked multi-core job holds the
// free slots back from everything BEHIND it (lower priority, or equal and younger), and jobs ahead
// of it still go first.
func TestPriorityWithMultiSlotReservation(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w", slotCaps(4, 0), nil)
	var run []*pb.JobOffer
	for i := 0; i < 4; i++ {
		e.submit(nil)
		o := w.offer()
		w.run(o)
		run = append(run, o)
	}
	big := e.submit(withPrio(5, cpuJob(4)))
	s1 := e.submit(nil) // lower priority than big, though submitted after: must not leapfrog it
	s2 := e.submit(nil)
	h := e.submit(withPrio(9)) // higher priority than big: goes first, as it is ahead in the queue
	sameIDs(t, "queue", e.queueOrder(), []string{h, big, s1, s2})

	w.finish2(run[0])
	if o := w.offer(); o.JobId != h {
		t.Fatalf("freed slot went to %s, want the higher-priority job %s", o.JobId, h)
	} else {
		run = append(run, o)
		w.run(o)
	}
	w.finish2(run[1]) // one slot free again; big (needs 4) cannot run, and s1/s2 must not take it
	w.expectNothing(150 * time.Millisecond)
	if r := e.get(s1).QueueReason; !strings.Contains(r, "held for job "+big) {
		t.Fatalf("s1 reason: %q", r)
	}
	w.finish2(run[2])
	w.expectNothing(100 * time.Millisecond)
	w.finish2(run[3])
	w.expectNothing(100 * time.Millisecond)
	w.finish2(run[4]) // h done: 4 free slots
	o := w.offer()
	if o.JobId != big {
		t.Fatalf("got %s, want the 4-slot job %s", o.JobId, big)
	}
	w.run(o)
	w.expectNothing(100 * time.Millisecond)
	w.result(o, 0, "ok")
	w.resultAck()
	got := []string{w.offer().JobId, w.offer().JobId}
	sameIDs(t, "after big", got, []string{s1, s2})
}

// Raising a blocked multi-core job's priority stops later jobs from taking the cores it is waiting for.
func TestSetPriorityProtectsMultiCoreJobFromStarvation(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w", slotCaps(4, 0), nil)
	var run []*pb.JobOffer
	for i := 0; i < 3; i++ {
		e.submit(nil)
		o := w.offer()
		w.run(o)
		run = append(run, o)
	}
	s1 := e.submit(nil)
	big := e.submit(cpuJob(4))
	s2 := e.submit(nil)
	s3 := e.submit(nil)
	if o := w.offer(); o.JobId != s1 { // the free core goes to the older job: FIFO among equals
		t.Fatalf("%s", o.JobId)
	} else {
		w.run(o)
		run = append(run, o)
	}
	e.setPrio(big, pb.PriorityMode_PRIORITY_TOP, 0)
	sameIDs(t, "queue", e.queueOrder(), []string{big, s2, s3})
	w.finish2(run[0])
	w.expectNothing(150 * time.Millisecond) // the freed core is held for big, not given to s2
	w.finish2(run[1])
	w.finish2(run[2])
	w.expectNothing(100 * time.Millisecond)
	w.finish2(run[3])
	if o := w.offer(); o.JobId != big {
		t.Fatalf("got %s want %s", o.JobId, big)
	}
}

// finish2 completes an already-offered job whose acknowledgement and phases were already sent.
func (f *fw) finish2(o *pb.JobOffer) {
	f.result(o, 0, "ok")
	f.resultAck()
}

// Queue order and priorities survive a restart, with both backends, and a worker that connects
// after the restart gets the jobs in that order.
func TestPriorityQueueSurvivesRestart(t *testing.T) {
	for _, kind := range []string{StoreSQLite, StoreFiles} {
		t.Run(kind, func(t *testing.T) {
			e := newEnv(t, func(c *Config) { c.Store = kind })
			prios := []int32{0, 3, 3, -2, 0, 7, 0, 3}
			var ids []string
			for i, p := range prios {
				ids = append(ids, e.submit(withPrio(p, func(s *pb.JobSpec) { s.Name = fmt.Sprintf("job%d", i) })))
			}
			e.setPrio(ids[4], pb.PriorityMode_PRIORITY_SET, 3) // joins the 3s, after the older ones
			e.setPrio(ids[0], pb.PriorityMode_PRIORITY_TOP, 0) // 8
			e.setPrio(ids[3], pb.PriorityMode_PRIORITY_BOTTOM, 0)
			want := []string{ids[0], ids[5], ids[1], ids[2], ids[4], ids[7], ids[6], ids[3]}
			sameIDs(t, "before restart", e.queueOrder(), want)
			cancelled := e.submit(withPrio(50))
			if _, err := e.jobs.Cancel(context.Background(), &pb.JobRef{JobId: cancelled}); err != nil {
				t.Fatal(err)
			}

			e.restart()
			sameIDs(t, "after restart", e.queueOrder(), want)
			for i, id := range want {
				if e.qpos(id) != uint32(i+1) {
					t.Fatalf("%s position %d", id, e.qpos(id))
				}
			}
			if got := e.get(ids[0]).Priority; got != 8 {
				t.Fatalf("priority %d", got)
			}
			if got := e.get(ids[3]).Priority; got != -2 { // already below every queued job: bottom leaves it alone
				t.Fatalf("priority %d", got)
			}
			if evs := priorityEvents(e.watch(ids[0], 0, false)); len(evs) != 1 || evs[0].New != 8 {
				t.Fatalf("%+v", evs)
			}
			// a priority change after the restart reorders as before, and survives a second restart
			e.setPrio(ids[6], pb.PriorityMode_PRIORITY_TOP, 0)
			want = []string{ids[6], ids[0], ids[5], ids[1], ids[2], ids[4], ids[7], ids[3]}
			sameIDs(t, "after change", e.queueOrder(), want)
			e.restart()
			sameIDs(t, "after second restart", e.queueOrder(), want)

			w := e.connect("late", slotCaps(1, 0), nil)
			for _, id := range want {
				o := w.offer()
				if o.JobId != id {
					t.Fatalf("late worker was offered %s, want %s", o.JobId, id)
				}
				w.finish(o)
			}
		})
	}
}
