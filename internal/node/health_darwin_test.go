package node

import (
	"encoding/binary"
	"testing"
)

func TestParseLoadavgDarwin(t *testing.T) {
	b := make([]byte, 24)
	binary.LittleEndian.PutUint32(b[0:], 2048)  // 1.0 with fscale 2048
	binary.LittleEndian.PutUint32(b[4:], 4096)  // 2.0
	binary.LittleEndian.PutUint32(b[8:], 1024)  // 0.5
	binary.LittleEndian.PutUint64(b[16:], 2048) // fscale
	l1, l5, l15, ok := parseLoadavgDarwin(b)
	if !ok || l1 != 1 || l5 != 2 || l15 != 0.5 {
		t.Errorf("%v %v %v %v", l1, l5, l15, ok)
	}
	if _, _, _, ok := parseLoadavgDarwin(b[:10]); ok {
		t.Error("short buffer accepted")
	}
}
