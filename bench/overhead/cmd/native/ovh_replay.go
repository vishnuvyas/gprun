package main

// Replay hook (not part of the guest source): OVH_MODE=ppd|1pass records the guest's Device
// calls for warm+timed steps (no GPU), then replays them on raw wgpu. Runs from init() so the
// copied guest main.go stays byte-identical to bench/gpurun/main.go modulo the import path.

import (
	"fmt"
	"math/rand"
	"os"
	"strconv"

	"gpurun/bench/overhead/gpushim"
	"gpurun/bench/overhead/replay"
	igpu "gpurun/internal/gpu"
)

type igpuH = igpu.Handle

func envInt(k string, d int) int {
	if v := os.Getenv(k); v != "" {
		n, _ := strconv.Atoi(v)
		return n
	}
	return d
}

func init() {
	mode := os.Getenv("OVH_MODE")
	if mode == "" {
		return
	}
	warm, timed := envInt("OVH_WARM", 20), envInt("OVH_STEPS", 200)
	total := warm + timed
	rec := replay.NewRecorder()
	gpu.SetDevice(rec)
	c := specCfg
	lo := newLayout(c)
	P := initParams(c, lo, rand.New(rand.NewSource(1)), 0.02, 0)
	m := NewModel(c, total+28, P)
	data := os.Getenv("OVH_DATA")
	if data == "" {
		data = "bench/data"
	}
	tr := newSampler(data+"/train.u8", 1+100, c)
	tok := make([]byte, c.B*(c.T+1))
	for step := 0; step < total; step++ {
		tr.batch(tok)
		m.SetStep(lrAt(step), step, step, tok)
		m.Forward()
		m.Backward()
	}
	var slots []int
	stride := envInt("OVH_LOSS_STRIDE", 50)
	for s := 0; s < total; s += stride {
		slots = append(slots, s)
	}
	slots = append(slots, total-1)
	fmt.Printf("recorded %d events\n", len(rec.Events))
	replay.Run(rec.Events, replay.Options{Mode: mode, Warm: warm, Timed: timed, Depth: envInt("OVH_DEPTH", 0),
		TS: os.Getenv("OVH_TS") != "", Hist: igpuHandle(m), LossSlots: slots})
	os.Exit(0)
}

func igpuHandle(m *Model) igpuH { return igpuH(gpu.HandleOf(m.hist)) }
