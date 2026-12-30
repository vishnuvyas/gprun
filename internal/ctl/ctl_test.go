package ctl

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestGateBlocksUntilResume(t *testing.T) {
	c := New()
	var mu sync.Mutex
	var evs []EventKind
	c.Subscribe(func(e Event) { mu.Lock(); evs = append(evs, e.Kind); mu.Unlock() })
	if err := c.Gate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.State() != Running || c.Flags() != 0 {
		t.Fatalf("state %v flags %d", c.State(), c.Flags())
	}
	c.Pause()
	if c.State() != Pausing || c.Flags()&FlagPauseRequested == 0 {
		t.Fatalf("state %v flags %d", c.State(), c.Flags())
	}
	done := make(chan error, 1)
	go func() { done <- c.Gate(context.Background()) }()
	if !c.WaitState(context.Background(), Paused, 2*time.Second) {
		t.Fatal("never became Paused")
	}
	select {
	case <-done:
		t.Fatal("Gate returned while paused")
	case <-time.After(60 * time.Millisecond):
	}
	if c.PausedTotal() < 50*time.Millisecond {
		t.Errorf("paused total %v", c.PausedTotal())
	}
	c.Resume()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if c.State() != Running {
		t.Errorf("state %v", c.State())
	}
	mu.Lock()
	defer mu.Unlock()
	want := []EventKind{EvPauseRequested, EvPaused, EvResumed}
	if len(evs) != 3 || evs[0] != want[0] || evs[1] != want[1] || evs[2] != want[2] {
		t.Errorf("events %v", evs)
	}
}

func TestGateCancel(t *testing.T) {
	c := New()
	c.Pause()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Gate(ctx) }()
	c.WaitState(context.Background(), Paused, 2*time.Second)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if c.Blocked() {
		t.Error("still blocked after cancel")
	}
}

func TestResumeBeforeBlockedIsACancel(t *testing.T) {
	c := New()
	var got []EventKind
	c.Subscribe(func(e Event) { got = append(got, e.Kind) })
	c.Pause()
	c.Resume()
	if len(got) != 2 || got[1] != EvPauseCanceled {
		t.Errorf("events %v", got)
	}
	c.Pause()
	c.Pause() // idempotent
	c.Resume()
	c.Resume()
	if len(got) != 4 {
		t.Errorf("events %v", got)
	}
}

func TestPausedSince(t *testing.T) {
	c := New()
	t0 := time.Now()
	pause := func(d time.Duration) {
		c.Pause()
		go c.Gate(context.Background())
		c.WaitState(context.Background(), Paused, time.Second)
		time.Sleep(d)
		c.Resume()
		time.Sleep(10 * time.Millisecond)
	}
	pause(60 * time.Millisecond)
	mid := time.Now()
	pause(40 * time.Millisecond)
	total, since := c.PausedTotal(), c.PausedSince(mid)
	if total < 95*time.Millisecond || total > 400*time.Millisecond {
		t.Errorf("total %v", total)
	}
	if since < 35*time.Millisecond || since > total-50*time.Millisecond {
		t.Errorf("since mid %v (total %v)", since, total)
	}
	if got := c.PausedSince(time.Now()); got != 0 {
		t.Errorf("since now %v", got)
	}
	_ = t0
}

func TestPausedAccountingStaysBounded(t *testing.T) {
	c := New()
	for i := 0; i < maxIntervals+60; i++ {
		c.Pause()
		go c.Gate(context.Background())
		c.WaitState(context.Background(), Paused, time.Second)
		c.Resume()
		for c.Blocked() {
			time.Sleep(time.Millisecond)
		}
	}
	c.mu.Lock()
	n := len(c.done)
	c.mu.Unlock()
	if n > maxIntervals {
		t.Errorf("%d intervals kept", n)
	}
	if c.PausedSince(time.Time{}) < 0 {
		t.Error("negative")
	}
}

func TestFlagsAndCommit(t *testing.T) {
	c := New()
	if _, err := c.Commit(context.Background(), 1, nil); !errors.Is(err, ErrDisabled) {
		t.Fatalf("no committer: %v", err)
	}
	c.SetCommitter(func(_ context.Context, step uint64, meta []byte) (uint64, error) {
		if step == 99 {
			return 0, ErrTooLarge
		}
		return step * 10, nil
	})
	c.RequestCheckpoint()
	c.RequestStop()
	if f := c.Flags(); f != FlagCheckpointRequested|FlagStopRequested {
		t.Fatalf("flags %b", f)
	}
	if _, err := c.Commit(context.Background(), 99, nil); !errors.Is(err, ErrTooLarge) {
		t.Fatal(err)
	}
	if c.Flags()&FlagCheckpointRequested == 0 {
		t.Error("a failed commit must not clear the request")
	}
	seq, err := c.Commit(context.Background(), 2, nil)
	if err != nil || seq != 20 {
		t.Fatalf("seq %d err %v", seq, err)
	}
	if f := c.Flags(); f != FlagStopRequested {
		t.Errorf("flags after commit %b", f)
	}
}

func TestClearStopWithdrawsTheRequest(t *testing.T) {
	c := New()
	if c.ClearStop() {
		t.Fatal("nothing to clear")
	}
	c.RequestStop()
	if !c.StopRequested() || c.Flags()&FlagStopRequested == 0 {
		t.Fatal("stop should be requested")
	}
	if !c.ClearStop() || c.StopRequested() || c.Flags()&FlagStopRequested != 0 {
		t.Fatal("ClearStop should withdraw it")
	}
	c.RequestStop() // can be raised again
	if c.Flags()&FlagStopRequested == 0 {
		t.Fatal("re-request")
	}
}
