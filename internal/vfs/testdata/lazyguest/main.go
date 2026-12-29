// Guest used by the vfs lazy-input test (GOOS=wasip1 GOARCH=wasm): verifies a lazily loaded
// /in/data/big.bin against the position-dependent pattern with random preads, a sequential read,
// seeks and stat, and checks that it cannot be modified. Args: <seed> <count>.
package main

import (
	"fmt"
	"io"
	"os"
	"strconv"
)

func pat(i uint64) byte { return byte(i*131 + (i>>8)*7 + (i>>20)*13) }

func check(p []byte, off uint64) int {
	bad := 0
	for j := range p {
		if p[j] != pat(off+uint64(j)) {
			bad++
		}
	}
	return bad
}

func res(what string, err error) { fmt.Printf("%s fail=%v\n", what, err != nil) }

func main() {
	seed, _ := strconv.ParseUint(os.Args[1], 10, 64)
	count, _ := strconv.Atoi(os.Args[2])
	f, err := os.Open("/in/data/big.bin")
	if err != nil {
		fmt.Println("OPEN FAILED", err)
		os.Exit(2)
	}
	st, err := f.Stat()
	if err != nil {
		fmt.Println("STAT FAILED", err)
		os.Exit(2)
	}
	size := uint64(st.Size())
	fmt.Printf("STAT size=%d mode=%v dir=%v\n", size, st.Mode().Perm(), st.IsDir())
	x := seed*2654435761 + 1
	next := func() uint64 { x ^= x << 13; x ^= x >> 7; x ^= x << 17; return x }
	bad, reads := 0, 0
	for i := 0; i < count; i++ {
		off := next() % size
		n := 1 + next()%200000
		buf := make([]byte, n)
		got, err := f.ReadAt(buf, int64(off))
		if err != nil && err != io.EOF {
			fmt.Printf("PREAD ERROR at %d: %v\n", off, err)
			os.Exit(3)
		}
		want := n
		if off+n > size {
			want = size - off
		}
		if uint64(got) != want {
			fmt.Printf("SHORT pread at %d: got %d want %d\n", off, got, want)
			bad++
			continue
		}
		bad += check(buf[:got], off)
		reads++
	}
	fmt.Printf("PREADS %d bad=%d\n", reads, bad)

	// seek + read, relative seek, seek from the end
	f.Seek(1000, io.SeekStart)
	b := make([]byte, 64)
	n, _ := io.ReadFull(f, b)
	fmt.Printf("SEEKREAD n=%d bad=%d\n", n, check(b[:n], 1000))
	f.Seek(36, io.SeekCurrent) // now at 1100
	n, _ = io.ReadFull(f, b)
	fmt.Printf("SEEKCUR n=%d bad=%d\n", n, check(b[:n], 1100))
	end, _ := f.Seek(-10, io.SeekEnd)
	tail, _ := io.ReadAll(f)
	fmt.Printf("TAIL off=%d n=%d bad=%d\n", end, len(tail), check(tail, uint64(end)))
	// sequential read of a prefix
	f.Seek(0, io.SeekStart)
	pre := make([]byte, 3<<20)
	n, _ = io.ReadFull(f, pre)
	fmt.Printf("PREFIX n=%d bad=%d\n", n, check(pre[:n], 0))
	f.Close()

	// directory listing reports the true size
	ents, err := os.ReadDir("/in/data")
	for _, e := range ents {
		if info, err := e.Info(); err == nil {
			fmt.Printf("DIR %s size=%d regular=%v\n", e.Name(), info.Size(), e.Type().IsRegular())
		}
	}

	// it is read-only
	try := func(what string, flag int) {
		f, err := os.OpenFile("/in/data/big.bin", flag, 0)
		if err == nil {
			_, err = f.WriteString("ZZZ")
			f.Close()
		}
		res(what, err)
	}
	try("open O_WRONLY", os.O_WRONLY)
	try("open O_RDWR", os.O_RDWR)
	try("open O_RDONLY|O_TRUNC", os.O_RDONLY|os.O_TRUNC)
	try("open O_APPEND", os.O_WRONLY|os.O_APPEND)
	res("write", os.WriteFile("/in/data/big.bin", []byte("x"), 0o644))
	res("truncate", os.Truncate("/in/data/big.bin", 0))
	res("chmod", os.Chmod("/in/data/big.bin", 0o777))
	res("remove", os.Remove("/in/data/big.bin"))
	res("rename", os.Rename("/in/data/big.bin", "/out/stolen"))
	res("new file", os.WriteFile("/in/data/new", []byte("x"), 0o644))
	// still intact
	g, _ := os.Open("/in/data/big.bin")
	one := make([]byte, 16)
	g.ReadAt(one, 77)
	fmt.Printf("AFTER bad=%d\n", check(one, 77))
	os.WriteFile("/out/done", []byte("ok"), 0o644)
}
