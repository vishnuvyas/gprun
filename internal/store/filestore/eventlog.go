package filestore

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
)

// eventLog is a per-job append-only event log: events.dat holds records
// (uvarint attempt, uvarint len, json) and events.idx holds one big-endian uint64 data offset per
// event, so seq N is found with a single 8-byte read and replay from any seq is a sequential scan.
// Writers keep file handles open only while the job is active; readers open their own handles.
type eventLog struct {
	dir string

	mu   sync.Mutex // serializes appends / handle management
	dat  *os.File
	idx  *os.File
	buf  []byte
	n    atomic.Uint64 // committed events
	size atomic.Int64  // committed data bytes
}

func openEventLog(dir string) (*eventLog, error) {
	l := &eventLog{dir: dir}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if err := l.recover(); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *eventLog) datPath() string { return filepath.Join(l.dir, "events.dat") }
func (l *eventLog) idxPath() string { return filepath.Join(l.dir, "events.idx") }

// recover trims torn tail records left by a crash and loads the counters.
func (l *eventLog) recover() error {
	dat, err := os.OpenFile(l.datPath(), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	defer dat.Close()
	idx, err := os.OpenFile(l.idxPath(), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	defer idx.Close()
	ist, err := idx.Stat()
	if err != nil {
		return err
	}
	dst, err := dat.Stat()
	if err != nil {
		return err
	}
	n := uint64(ist.Size() / 8)
	var end int64
	for n > 0 {
		var b [8]byte
		if _, err := idx.ReadAt(b[:], int64(n-1)*8); err != nil {
			n--
			continue
		}
		off := int64(binary.BigEndian.Uint64(b[:]))
		if off >= dst.Size() {
			n--
			continue
		}
		e, ok := recordEnd(dat, off, dst.Size())
		if !ok {
			n--
			continue
		}
		end = e
		break
	}
	if err := idx.Truncate(int64(n) * 8); err != nil {
		return err
	}
	if err := dat.Truncate(end); err != nil {
		return err
	}
	l.n.Store(n)
	l.size.Store(end)
	return nil
}

func recordEnd(f *os.File, off, limit int64) (int64, bool) {
	var hdr [2 * binary.MaxVarintLen64]byte
	n, _ := f.ReadAt(hdr[:], off)
	_, k1 := binary.Uvarint(hdr[:n])
	if k1 <= 0 {
		return 0, false
	}
	ln, k2 := binary.Uvarint(hdr[k1:n])
	if k2 <= 0 {
		return 0, false
	}
	e := off + int64(k1+k2) + int64(ln)
	if e > limit || e < off {
		return 0, false
	}
	return e, true
}

func (l *eventLog) openWriters() error {
	if l.dat != nil {
		return nil
	}
	dat, err := os.OpenFile(l.datPath(), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	idx, err := os.OpenFile(l.idxPath(), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		dat.Close()
		return err
	}
	l.dat, l.idx = dat, idx
	return nil
}

// append stores one event and returns its seq (gapless, from 1).
func (l *eventLog) append(attempt uint32, js []byte) (uint64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.openWriters(); err != nil {
		return 0, err
	}
	off := l.size.Load()
	b := l.buf[:0]
	b = binary.AppendUvarint(b, uint64(attempt))
	b = binary.AppendUvarint(b, uint64(len(js)))
	b = append(b, js...)
	l.buf = b
	if _, err := l.dat.Write(b); err != nil {
		return 0, err
	}
	var ib [8]byte
	binary.BigEndian.PutUint64(ib[:], uint64(off))
	if _, err := l.idx.Write(ib[:]); err != nil {
		return 0, err
	}
	l.size.Store(off + int64(len(b)))
	seq := l.n.Add(1)
	return seq, nil
}

// sync flushes the writer handles to disk.
func (l *eventLog) sync() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.dat != nil {
		l.dat.Sync()
		l.idx.Sync()
	}
}

// closeWriters syncs and releases the writer handles (they reopen lazily on the next append).
func (l *eventLog) closeWriters() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.dat != nil {
		l.dat.Sync()
		l.idx.Sync()
		l.dat.Close()
		l.idx.Close()
		l.dat, l.idx = nil, nil
	}
}

func (l *eventLog) count() uint64 { return l.n.Load() }

// read calls fn for every committed event with seq > after (up to the count at call time) and
// returns the last seq delivered.
func (l *eventLog) read(after uint64, fn func(seq uint64, attempt uint32, js []byte) error) (uint64, error) {
	n := l.n.Load()
	size := l.size.Load()
	if after >= n {
		return after, nil
	}
	dat, err := os.Open(l.datPath())
	if err != nil {
		return after, err
	}
	defer dat.Close()
	idx, err := os.Open(l.idxPath())
	if err != nil {
		return after, err
	}
	defer idx.Close()
	var ob [8]byte
	if _, err := idx.ReadAt(ob[:], int64(after)*8); err != nil {
		return after, err
	}
	off := int64(binary.BigEndian.Uint64(ob[:]))
	if off > size {
		return after, errors.New("event index corrupt")
	}
	r := bufio.NewReaderSize(io.NewSectionReader(dat, off, size-off), 64<<10)
	last := after
	for seq := after + 1; seq <= n; seq++ {
		attempt, err := binary.ReadUvarint(r)
		if err != nil {
			return last, err
		}
		ln, err := binary.ReadUvarint(r)
		if err != nil {
			return last, err
		}
		js := make([]byte, ln)
		if _, err := io.ReadFull(r, js); err != nil {
			return last, err
		}
		if err := fn(seq, uint32(attempt), js); err != nil {
			return last, err
		}
		last = seq
	}
	return last, nil
}
