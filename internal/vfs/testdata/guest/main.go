// Guest used by the vfs end-to-end test (GOOS=wasip1 GOARCH=wasm).
package main

import (
	"fmt"
	"os"
)

func rd(p string) {
	b, err := os.ReadFile(p)
	fmt.Printf("READ %s err=%v\n%s", p, err != nil, b)
}

func res(what string, err error) {
	fmt.Printf("%s fail=%v\n", what, err != nil)
}

func main() {
	rd("/in/data/x.txt")
	rd("/job/spec.json")
	rd("/node/info.json")
	res("write /out/a.txt", os.WriteFile("/out/a.txt", []byte("alpha"), 0o644))
	os.MkdirAll("/out/sub", 0o755)
	res("write /out/sub/b.bin", os.WriteFile("/out/sub/b.bin", []byte{0, 1, 2, 255}, 0o644))
	res("write /tmp/t", os.WriteFile("/tmp/t", []byte("t"), 0o644))
	res("write /in/x", os.WriteFile("/in/x", []byte("x"), 0o644))
	res("overwrite /in/data/x.txt", os.WriteFile("/in/data/x.txt", []byte("x"), 0o644))
	res("write /job/spec.json", os.WriteFile("/job/spec.json", []byte("x"), 0o644))
	res("write /node/new", os.WriteFile("/node/new", []byte("x"), 0o644))
	_, err := os.ReadFile("/etc/passwd")
	res("read /etc/passwd", err)
	_, err = os.ReadFile("/../etc/passwd")
	res("read /../etc/passwd", err)
	_, err = os.ReadFile("/out/../../etc/passwd")
	res("read /out/../../etc/passwd", err)
	_, err = os.ReadFile("/out/../in/../../../etc/passwd")
	res("read deep escape", err)
	res("symlink in /out", os.Symlink("/etc/passwd", "/out/link"))
	res("symlink escape rel", os.Symlink("../in/data/x.txt", "/out/link2"))
}
