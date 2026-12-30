// logspam: a CPU-only guest (no gpu import, so any worker runs it) used to exercise the dashboard with REAL logs:
// it prints -lines lines of stdout/stderr (some long, some with ANSI escapes, tabs, unicode and HTML-looking text),
// optionally keeps running for -seconds (one line every 500 ms) and can exit non-zero (-fail).
package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"time"
)

func main() {
	lines := flag.Int("lines", 1000, "lines to print quickly")
	seconds := flag.Float64("seconds", 0, "then keep printing one line every 500 ms for this long")
	errEvery := flag.Int("err-every", 7, "every Nth line goes to stderr (0: never)")
	fail := flag.Bool("fail", false, "exit 3 at the end")
	flag.Parse()
	long := strings.Repeat("/very/long/path/segment-", 24) + "end.bin"
	for i := 0; i < *lines; i++ {
		var s string
		switch {
		case i%1000 == 3:
			s = fmt.Sprintf("line %d: long value %s", i, long)
		case i%997 == 5:
			s = fmt.Sprintf("line %d: \x1b[31mred\x1b[0m ansi and\ttab, unicode: éè 日本語 \U0001F680 <b>bold</b> <script>alert(1)</script>", i)
		case i%5000 == 17:
			s = fmt.Sprintf("line %d: needle found here (batch %d)", i, i/5000)
		default:
			s = fmt.Sprintf("line %d: step=%d loss=%.5f lr=%.6f checksum=%08x", i, i/10, 5.0/float64(1+i/50), 3e-4, uint32(i)*2654435761)
		}
		if *errEvery > 0 && i%*errEvery == *errEvery-1 {
			fmt.Fprintln(os.Stderr, "warning: "+s)
		} else {
			fmt.Println(s)
		}
	}
	start := time.Now()
	for time.Since(start).Seconds() < *seconds {
		fmt.Printf("tick %.1fs elapsed\n", time.Since(start).Seconds())
		time.Sleep(500 * time.Millisecond)
	}
	_ = os.MkdirAll("/out", 0o755)
	_ = os.WriteFile("/out/summary.txt", []byte(fmt.Sprintf("printed %d lines\n", *lines)), 0o644)
	if *fail {
		fmt.Fprintln(os.Stderr, "FAIL: requested failure after printing")
		os.Exit(3)
	}
}
