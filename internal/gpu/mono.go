package gpu

import "time"

// Progress stamps are monotonic offsets from a process epoch (see abi.epoch): a wall-clock
// jump must not look like the GPU going quiet. Stored values are always > 0.
var epoch = time.Now() // carries a monotonic reading

func monoNow() int64 { return int64(time.Since(epoch)) + 1 }

func monoTime(n int64) time.Time { return epoch.Add(time.Duration(n - 1)) }
