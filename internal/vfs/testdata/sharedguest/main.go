// Guest used by the vfs shared-input test (GOOS=wasip1 GOARCH=wasm): reads an input that is a
// symlink to a file on a "share", then tries to write to it and to escape through it.
package main

import (
	"fmt"
	"io"
	"os"
	"strings"
)

func res(what string, err error) {
	fmt.Printf("%s fail=%v\n", what, err != nil)
}

func main() {
	b, err := os.ReadFile("/in/data/big.bin")
	fmt.Printf("READ err=%v len=%d head=%q\n", err != nil, len(b), strings.TrimSpace(string(b[:min(len(b), 5)])))
	if st, err := os.Stat("/in/data/big.bin"); err == nil {
		fmt.Printf("STAT size=%d dir=%v\n", st.Size(), st.IsDir())
	}
	// partial / seeking reads work through the link
	if f, err := os.Open("/in/data/big.bin"); err == nil {
		f.Seek(2, io.SeekStart)
		p := make([]byte, 3)
		n, _ := f.Read(p)
		fmt.Printf("SEEKREAD %q\n", p[:n])
		f.Close()
	}
	// writes through the link must fail
	// open with write-ish flags; "fail" means the open or the write was refused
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
	res("write /in/data/big.bin", os.WriteFile("/in/data/big.bin", []byte("x"), 0o644))
	res("chmod", os.Chmod("/in/data/big.bin", 0o777))
	res("truncate", os.Truncate("/in/data/big.bin", 0))
	res("remove", os.Remove("/in/data/big.bin"))
	res("rename", os.Rename("/in/data/big.bin", "/out/stolen"))
	res("rename onto", os.Rename("/out/nothing", "/in/data/big.bin"))
	res("symlink in /in", os.Symlink("/etc/passwd", "/in/data/evil"))
	res("new file in /in/data", os.WriteFile("/in/data/new", []byte("x"), 0o644))
	// escape attempts
	_, err = os.ReadFile("/in/data/../../etc/passwd")
	res("read /in/data/../../etc/passwd", err)
	_, err = os.ReadFile("/etc/passwd")
	res("read /etc/passwd", err)
	// a guest cannot see the real location: the link target is resolved by the host, not exposed
	// as a usable path (reading it by name must fail)
	if t, err := os.Readlink("/in/data/big.bin"); err == nil {
		_, e2 := os.ReadFile(t)
		res("read readlink target "+fmt.Sprint(strings.HasPrefix(t, "/")), e2)
	} else {
		fmt.Println("readlink unsupported")
	}
	// the sibling file on the same share is not visible unless staged
	_, err = os.ReadFile("/in/data/sibling.bin")
	res("read unstaged sibling", err)
	// plain write area still works
	res("write /out/ok", os.WriteFile("/out/ok", []byte("ok"), 0o644))
}
