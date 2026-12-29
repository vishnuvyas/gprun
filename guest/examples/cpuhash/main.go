// cpuhash: a CPU-only distributed-mode demo (no gpu module, so it runs on any worker, including
// GPU-less Linux ones). Hashes every file under /in, counts primes below params["limit"] (default
// 5,000,000), and writes /out/report.json including which node ran it (from /node/info.json).
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"
)

func fail(f string, a ...any) {
	fmt.Fprintf(os.Stderr, "FAIL: "+f+"\n", a...)
	os.Exit(3)
}

func main() {
	var spec struct {
		JobID  string            `json:"job_id"`
		Params map[string]string `json:"params"`
	}
	var node map[string]any
	for path, v := range map[string]any{"/job/spec.json": &spec, "/node/info.json": &node} {
		b, err := os.ReadFile(path)
		if err != nil {
			fail("%v", err)
		}
		if err := json.Unmarshal(b, v); err != nil {
			fail("%s: %v", path, err)
		}
	}
	fmt.Printf("job %v ran on worker %v: %v/%v, %v cores, gpu=%v\n", spec.JobID, node["name"], node["os"], node["arch"], node["cpu_cores"], node["gpu"])

	type fileInfo struct {
		Path   string `json:"path"`
		Size   int64  `json:"size"`
		SHA256 string `json:"sha256"`
	}
	var files []fileInfo
	err := filepath.WalkDir("/in", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		h := sha256.New()
		n, err := io.Copy(h, f)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel("/in", p)
		files = append(files, fileInfo{rel, n, hex.EncodeToString(h.Sum(nil))})
		return nil
	})
	if err != nil {
		fail("%v", err)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })

	limit := 5_000_000
	if s, ok := spec.Params["limit"]; ok {
		l, err := strconv.Atoi(s)
		if err != nil || l < 2 {
			fail("bad limit %q", s)
		}
		limit = l
	}
	start := time.Now()
	sieve := make([]bool, limit+1)
	primes := 0
	for i := 2; i <= limit; i++ {
		if !sieve[i] {
			primes++
			for j := i * i; j <= limit; j += i {
				sieve[j] = true
			}
		}
	}
	took := time.Since(start)

	report, _ := json.MarshalIndent(map[string]any{
		"worker":   node["name"],
		"os":       node["os"],
		"arch":     node["arch"],
		"gpu":      node["gpu"],
		"files":    files,
		"limit":    limit,
		"primes":   primes,
		"prime_ms": took.Milliseconds(),
	}, "", "  ")
	if err := os.WriteFile("/out/report.json", append(report, '\n'), 0o644); err != nil {
		fail("%v", err)
	}
	fmt.Printf("hashed %d files, %d primes below %d in %v\n", len(files), primes, limit, took.Round(time.Millisecond))
}
