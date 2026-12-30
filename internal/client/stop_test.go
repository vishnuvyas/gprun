package client

import (
	"strings"
	"testing"

	"gpurun/internal/pb"
)

func (s *srvSession) stopJob(id string, attempt uint32, withdraw bool) {
	s.send(&pb.ServerMessage{Msg: &pb.ServerMessage_StopJob{StopJob: &pb.StopJob{JobId: id, Attempt: attempt, Reason: "migration", Withdraw: withdraw}}})
}

func (s *srvSession) waitStopAck(t *testing.T, id string) *pb.StopAck {
	t.Helper()
	m := s.wait(t, "stop ack", func(m *pb.WorkerMessage) bool { return m.GetStopAck().GetJobId() == id })
	return m.GetStopAck()
}

// A stop for a job the worker does not run, or whose package cannot checkpoint, is refused with a
// reason (the server then aborts the migration and the job keeps running).
func TestStopJobRefusals(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	startWorker(t, f, nil)
	ss := f.waitSession(t)

	ss.stopJob("ghost", 1, false)
	if a := ss.waitStopAck(t, "ghost"); a.Accepted || !strings.Contains(a.Reason, "not running") {
		t.Fatalf("%+v", a)
	}
	ss.offer("s1", 1, f.spec(t, []string{"spin"}, nil, nil)) // a package without checkpoint support
	ss.waitPhase(t, "s1", pb.JobPhase_PHASE_RUNNING)
	ss.wait(t, "guest running", func(m *pb.WorkerMessage) bool {
		return m.GetEvent() != nil && strings.Contains(string(m.GetEvent().Json), "spinning")
	})
	ss.stopJob("s1", 1, false)
	if a := ss.waitStopAck(t, "s1"); a.Accepted || !strings.Contains(a.Reason, "does not support checkpoints") {
		t.Fatalf("%+v", a)
	}
	ss.cancelJob("s1", 1)
	ss.waitResult(t, "s1")
}
