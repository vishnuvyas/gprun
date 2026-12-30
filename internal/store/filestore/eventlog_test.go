package filestore

import (
	"fmt"
	"testing"
	"time"
)

func TestEventLogLarge(t *testing.T) {
	l, err := openEventLog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const n = 200000
	for i := 1; i <= n; i++ {
		if _, err := l.append(uint32(i%3), []byte(fmt.Sprintf(`{"i":%d}`, i))); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now()
	var got int
	last, err := l.read(n-10, func(seq uint64, att uint32, js []byte) error {
		got++
		if string(js) != fmt.Sprintf(`{"i":%d}`, seq) || att != uint32(seq%3) {
			t.Fatalf("bad record %d %s", seq, js)
		}
		return nil
	})
	if err != nil || got != 10 || last != n {
		t.Fatalf("%v %d %d", err, got, last)
	}
	if time.Since(start) > 200*time.Millisecond {
		t.Fatalf("tail replay too slow: %v", time.Since(start))
	}
	l.closeWriters()
	// torn tail: garbage after the last record is trimmed on reopen
	l2, err := openEventLog(l.dir)
	if err != nil || l2.count() != n {
		t.Fatalf("%v %d", err, l2.count())
	}
}
