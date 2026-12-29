package node

import "testing"

func TestParseVMStat(t *testing.T) {
	in := "Mach Virtual Memory Statistics: (page size of 16384 bytes)\nPages free:                               100.\nPages active:                             999.\nPages inactive:                           50.\nPages speculative:                        10.\n"
	if got := parseVMStat([]byte(in)); got != 160*16384 {
		t.Errorf("got %d", got)
	}
}
