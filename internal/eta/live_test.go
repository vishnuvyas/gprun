package eta

import (
	"math"
	"reflect"
	"testing"
	"time"
)

func sec(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

func TestLiveSteadyRate(t *testing.T) {
	l := NewLive(Unknown("none"))
	// 1000 steps at 2 steps/s: 500 s total. Heartbeat every 10 s.
	for ts := 10.0; ts <= 200; ts += 10 {
		l.Observe(sec(ts), int64(ts*2), 1000)
	}
	p := l.Snapshot(sec(200))
	if !p.RemainingKnown || p.Basis != LiveProgress || math.Abs(p.Fraction-0.4) > 1e-9 {
		t.Fatalf("%+v", p)
	}
	if math.Abs(p.RemainingP50-300) > 3 {
		t.Errorf("remaining %v want ~300", p.RemainingP50)
	}
	if p.RemainingP80 <= p.RemainingP50 || p.RemainingP80 > 1.3*p.RemainingP50 {
		t.Errorf("p80 %v vs p50 %v", p.RemainingP80, p.RemainingP50)
	}
	// time passing without a heartbeat counts down
	if q := l.Snapshot(sec(205)); math.Abs(q.RemainingP50-295) > 3 {
		t.Errorf("after 5 s: %v", q.RemainingP50)
	}
}

func TestLiveFollowsSlowdown(t *testing.T) {
	l := NewLive(Unknown(""))
	ts, step := 0.0, 0.0
	for ; ts < 200; ts += 10 { // 2 steps/s
		step += 20
		l.Observe(sec(ts+10), int64(step), 2000)
	}
	fast := l.Snapshot(sec(200)).RemainingP50 // (2000-400)/2 = 800 s
	for i := 0; i < 20; i++ {                 // now 0.5 steps/s
		step += 5
		l.Observe(sec(ts+10), int64(step), 2000)
		ts += 10
	}
	slow := l.Snapshot(sec(ts)).RemainingP50
	wantSlow := (2000 - step) / 0.5
	if math.Abs(fast-800) > 20 {
		t.Errorf("fast phase: %v", fast)
	}
	if slow < 0.6*wantSlow || slow > 1.1*wantSlow {
		t.Errorf("after the slowdown remaining %v should approach %v", slow, wantSlow)
	}
}

func TestLiveStallReadAsSlowdown(t *testing.T) {
	l := NewLive(Unknown(""))
	for ts := 10.0; ts <= 100; ts += 10 {
		l.Observe(sec(ts), int64(ts), 1000) // 1 step/s
	}
	at := l.Snapshot(sec(100)).RemainingP50 // 900
	stalled := l.Snapshot(sec(400)).RemainingP50
	if stalled <= at-300 { // plain countdown would be 600; a 300 s silence must not look like progress
		t.Errorf("remaining %v after a 300 s silence, countdown would say %v", stalled, at-300)
	}
}

func TestLiveBlendsPriorAtFirst(t *testing.T) {
	prior := Estimate{Known: true, P50: 1000, P80: 1600}
	l := NewLive(prior)
	// before any progress: the prior alone
	if p := l.Snapshot(sec(50)); p.Basis != LivePrior || math.Abs(p.RemainingP50-950) > 1e-9 || p.RemainingP80 != 1550 {
		t.Fatalf("%+v", p)
	}
	l.Observe(sec(20), 10, 1000) // baseline only
	if p := l.Snapshot(sec(20)); p.Basis != LivePrior {
		t.Fatalf("one beat cannot give a rate: %+v", p)
	}
	// the guest is much slower than the prior says: 1 % in 20 s -> 2000 s total
	l.Observe(sec(40), 20, 1000) // 0.5 step/s; fraction 0.02
	early := l.Snapshot(sec(40))
	if early.Basis == LiveProgress {
		t.Errorf("at 2 %% the prior should still carry weight: %+v", early)
	}
	var last Progress
	for ts, step := 60.0, 30; step <= 900; ts, step = ts+20, step+10 {
		l.Observe(sec(ts), int64(step), 1000)
		last = l.Snapshot(sec(ts))
	}
	if last.Basis != LiveProgress {
		t.Errorf("by 90 %% the live rate dominates: %+v", last)
	}
	// live (0.5 steps/s) says (1000-900)/0.5 = 200 s left; the prior would say much more or nothing
	if math.Abs(last.RemainingP50-200) > 30 {
		t.Errorf("remaining %v", last.RemainingP50)
	}
	if !(early.RemainingP50 > 950 && early.RemainingP50 < 1960) {
		t.Errorf("early blend %v should lie between the prior (960) and the live figure (1960)", early.RemainingP50)
	}
}

// Pause exclusion: the caller supplies ACTIVE time (wall time minus time paused). A scripted run
// with an hour-long pause in the middle gives exactly the answer of the same run without it, while
// feeding raw wall time would badly overestimate the remaining time. While paused, active time
// stands still, so the remaining time does not shrink.
func TestLivePauseExclusion(t *testing.T) {
	type pauseSpan struct{ from, to float64 }
	activeAt := func(wall float64, pauses []pauseSpan) float64 {
		a := wall
		for _, p := range pauses {
			if wall > p.from {
				a -= math.Min(wall, p.to) - p.from
			}
		}
		return a
	}
	// 1 step/s of ACTIVE time, 100 steps; a beat every 10 s; the pause covers wall 55..3655
	pauses := []pauseSpan{{55, 3655}}
	run := func(pauses []pauseSpan, useActive bool) Progress {
		l := NewLive(Estimate{Known: true, P50: 400, P80: 600})
		wall := 0.0
		for i := 1; i <= 10; i++ {
			wall += 10
			if len(pauses) > 0 && i == 6 {
				wall += 3600 // the pause happened before beat 6
			}
			t := wall
			if useActive {
				t = activeAt(wall, pauses)
			}
			l.Observe(sec(t), int64(i*10), 100)
		}
		end := wall
		if useActive {
			end = activeAt(wall, pauses)
		}
		return l.Snapshot(sec(end))
	}
	clean := run(nil, true)
	withPause := run(pauses, true)
	if !reflect.DeepEqual(clean, withPause) {
		t.Errorf("a pause changed the estimate:\nclean:  %+v\npaused: %+v", clean, withPause)
	}
	naive := run(pauses, false)
	if reflect.DeepEqual(naive, clean) || naive.ElapsedActive < 3600 {
		t.Errorf("sanity: raw wall-clock input should differ from active-clock input: %+v", naive)
	}
	if withPause.ElapsedActive != 100 {
		t.Errorf("active elapsed %v want 100", withPause.ElapsedActive)
	}
	// snapshots taken while paused (active time frozen) repeat the same remaining time
	l := NewLive(Unknown(""))
	for i := 1; i <= 5; i++ {
		l.Observe(sec(float64(i)*10), int64(i*10), 100)
	}
	x, y := l.Snapshot(sec(50)), l.Snapshot(sec(50))
	if x.RemainingP50 != y.RemainingP50 || math.Abs(x.RemainingP50-50) > 1 {
		t.Errorf("%v %v", x.RemainingP50, y.RemainingP50)
	}
}

func TestLiveIndeterminateAndPriorExhausted(t *testing.T) {
	l := NewLive(Estimate{Known: true, P50: 100, P80: 150})
	l.Observe(sec(5), 3, 0) // heartbeat(i, 0): no total
	if p := l.Snapshot(sec(5)); p.HasFraction || p.Basis != LivePrior || p.RemainingP50 != 95 {
		t.Errorf("%+v", p)
	}
	// past the p50 the prior shrinks to half of what is left of the p80; past the p80 it says nothing
	if p := l.Snapshot(sec(120)); !p.RemainingKnown || p.RemainingP50 != 15 || p.RemainingP80 != 30 {
		t.Errorf("%+v", p)
	}
	if p := l.Snapshot(sec(200)); p.RemainingKnown {
		t.Errorf("an exhausted prior must not invent a remaining time: %+v", p)
	}
	u := NewLive(Unknown(""))
	if p := u.Snapshot(sec(10)); p.RemainingKnown {
		t.Errorf("no prior and no progress is unknown: %+v", p)
	}
}

func TestLiveMarks(t *testing.T) {
	l := NewLive(Unknown(""))
	for i := 1; i <= 100; i++ {
		l.Observe(sec(float64(i)*2), int64(i), 100) // 200 s total, a beat every 2 s
	}
	p := l.Snapshot(sec(200))
	if len(p.Marks) != 3 {
		t.Fatalf("marks %v", p.Marks)
	}
	for _, m := range p.Marks {
		if math.Abs(m.PredictedTotal-200) > 6 {
			t.Errorf("mark %.2f predicted %v want ~200", m.Fraction, m.PredictedTotal)
		}
	}
	if p.Marks[0].Fraction != 0.25 || p.Marks[2].Fraction != 0.75 {
		t.Errorf("%v", p.Marks)
	}
}

func TestLiveCounterReset(t *testing.T) {
	l := NewLive(Unknown(""))
	for i := 1; i <= 5; i++ {
		l.Observe(sec(float64(i)*10), int64(i*10), 100)
	}
	l.Observe(sec(60), 0, 100) // guest restarted its counter
	if p := l.Snapshot(sec(60)); p.RemainingKnown {
		t.Errorf("after a reset there is no rate yet: %+v", p)
	}
	l.Observe(sec(70), 10, 100)
	l.Observe(sec(80), 20, 100)
	if p := l.Snapshot(sec(80)); !p.RemainingKnown || math.Abs(p.RemainingP50-80) > 2 {
		t.Errorf("%+v", p)
	}
}
