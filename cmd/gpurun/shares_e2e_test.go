package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpurun/internal/blobs"
)

// treeContains reports whether any file name under dir contains sub.
func treeContains(dir, sub string) bool {
	found := false
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && strings.Contains(d.Name(), sub) {
			found = true
		}
		return nil
	})
	return found
}

func hexOf(content string) string {
	return strings.TrimPrefix(blobs.DigestBytes([]byte(content)), "sha256:")
}

// One job read in place from a share (nothing uploaded, nothing cached), one streamed, a second
// run of the streamed input served from the worker's cache, and a shared+fallback job whose
// share the worker does not have (streamed from the server).
func TestE2ESharedStreamCacheNegotiation(t *testing.T) {
	tar := guestPackage(t)
	shareRoot := t.TempDir()
	env := startE2EShares(t, true, map[string]string{"lab": shareRoot})
	work := t.TempDir()
	out := func(n string) string { return filepath.Join(work, n) }

	// ---- shared: the file exists only on the share; submit hashes it but uploads nothing ----
	sharedContent := "from the share"
	sp := filepath.Join(shareRoot, "greeting.txt")
	os.WriteFile(sp, []byte(sharedContent), 0o644)
	old := time.Now().Add(-time.Hour)
	os.Chtimes(sp, old, old)
	code, so, se := env.cli(t, "submit", tar, "--input-shared", "lab:greeting.txt", "--share", "lab="+shareRoot, "--wait", "--out", out("a"))
	if code != 0 {
		t.Fatalf("shared submit: %d\n%s\n%s", code, so, se)
	}
	jobA := strings.Split(strings.TrimSpace(so), "\n")[0]
	if got, _ := os.ReadFile(filepath.Join(out("a"), "result.txt")); !strings.HasPrefix(string(got), "FROM THE SHARE|") {
		t.Errorf("result: %q", got)
	}
	if !strings.Contains(se, "not uploaded") || strings.Contains(se, "uploaded greeting") {
		t.Errorf("submit stderr: %q", se)
	}
	if treeContains(filepath.Join(env.dir, "data", "blobs"), hexOf(sharedContent)) {
		t.Error("the shared input was uploaded to the server")
	}
	if treeContains(filepath.Join(env.dir, "worker", "blobs"), hexOf(sharedContent)) {
		t.Error("the worker cached the shared input")
	}
	if !strings.Contains(se, "source=shared") || !strings.Contains(se, "verify=hash") {
		t.Errorf("input_source event not shown while waiting: %q", se)
	}
	code, so, _ = env.cli(t, "jobs", "get", jobA)
	if code != 0 || !strings.Contains(so, "input sources:") || !strings.Contains(so, "greeting.txt") || !strings.Contains(so, "shared") ||
		!strings.Contains(so, "verify=hash") || !strings.Contains(so, "1 on a shared file share") {
		t.Errorf("jobs get: %s", so)
	}
	if strings.Contains(so, shareRoot) {
		t.Errorf("jobs get leaks the worker's host path: %s", so)
	}
	if code, so, _ = env.cli(t, "workers"); code != 0 || !strings.Contains(so, "SHARES") || !strings.Contains(so, "lab") || strings.Contains(so, shareRoot) {
		t.Errorf("workers: %d\n%s", code, so)
	}

	// ---- stream, then cache ----
	g := writeFile(t, work, "greeting.txt", "streamed bytes")
	code, so, se = env.cli(t, "submit", tar, "--input", "greeting.txt="+g, "--wait", "--out", out("b"))
	if code != 0 || !strings.Contains(se, "uploaded ") || !strings.Contains(se, "source=stream") {
		t.Fatalf("stream submit: %d\n%s\n%s", code, so, se)
	}
	jobB := strings.Split(strings.TrimSpace(so), "\n")[0]
	code, so, se = env.cli(t, "submit", tar, "--input", "greeting.txt="+g, "--wait", "--out", out("b2"))
	if code != 0 || strings.Contains(se, "uploaded ") || !strings.Contains(se, "source=cache") {
		t.Fatalf("second run: %d\n%s\n%s", code, so, se)
	}
	jobB2 := strings.Split(strings.TrimSpace(so), "\n")[0]
	if _, so, _ = env.cli(t, "jobs", "get", jobB); !strings.Contains(so, "stream") {
		t.Errorf("jobs get B: %s", so)
	}
	if _, so, _ = env.cli(t, "jobs", "get", jobB2); !strings.Contains(so, "cache") {
		t.Errorf("jobs get B2: %s", so)
	}

	// ---- shared + uploaded fallback, but the worker has no share "elsewhere": streamed ----
	fb := filepath.Join(work, "fb")
	writeFile(t, fb, "greeting.txt", "fallback bytes")
	code, so, se = env.cli(t, "submit", tar, "--input-shared", "elsewhere:greeting.txt", "--share", "elsewhere="+fb,
		"--input-shared-fallback", "--wait", "--out", out("c"))
	if code != 0 || !strings.Contains(se, "uploaded as fallback") || !strings.Contains(se, "source=stream") {
		t.Fatalf("fallback submit: %d\n%s\n%s", code, so, se)
	}
	if got, _ := os.ReadFile(filepath.Join(out("c"), "result.txt")); !strings.HasPrefix(string(got), "FALLBACK BYTES|") {
		t.Errorf("result: %q", got)
	}
	jobC := strings.Split(strings.TrimSpace(so), "\n")[0]
	if _, so, _ = env.cli(t, "jobs", "get", jobC); !strings.Contains(so, "fell back from elsewhere:greeting.txt") || !strings.Contains(so, "not configured") {
		t.Errorf("jobs get C: %s", so)
	}

	// ---- shared-only on a share no worker has: stays queued, says why ----
	code, so, se = env.cli(t, "submit", tar, "--input-shared", "elsewhere:greeting.txt")
	if code != 0 {
		t.Fatalf("submit: %d %s", code, se)
	}
	jobD := strings.TrimSpace(so)
	time.Sleep(200 * time.Millisecond)
	code, so, _ = env.cli(t, "jobs", "get", jobD)
	if code != 0 || !strings.Contains(so, "QUEUED") || !strings.Contains(so, "waiting:") || !strings.Contains(so, "elsewhere") {
		t.Errorf("queued job: %s", so)
	}
	env.cli(t, "jobs", "cancel", jobD)
}

func TestE2ESharedSubmitErrors(t *testing.T) {
	tar := guestPackage(t)
	env := startE2E(t, false)
	d := t.TempDir()
	cases := map[string][]string{
		"host path as root": {"--input-shared", "/mnt/lab:f"},
		"dotdot":            {"--input-shared", "lab:../x"},
		"no rel":            {"--input-shared", "lab"},
		"abs guest":         {"--input-shared", "lab:f=/abs"},
		"fallback no share": {"--input-shared", "lab:f", "--input-shared-fallback"},
		"full no share":     {"--input-shared", "lab:f", "--verify", "full"},
		"bad verify":        {"--input-shared", "lab:f", "--verify", "sometimes"},
		"share unused":      {"--input-shared", "lab:f", "--share", "other=" + d},
		"verify w/o shared": {"--verify", "none"},
		"dup guest":         {"--input-shared", "lab:f", "--input-shared", "lab:g=f"},
		"share missing dir": {"--input-shared", "lab:f", "--share", "lab=" + filepath.Join(d, "nope")},
	}
	for name, args := range cases {
		code, so, se := env.cli(t, "submit", append([]string{tar}, args...)...)
		if code == 0 {
			t.Errorf("%s: accepted (%s)", name, so)
		}
		_ = se
	}
	// an escape through a symlink on the submitter's own share is refused before anything is sent
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "secret"), []byte("x"), 0o644)
	root := filepath.Join(d, "root")
	os.MkdirAll(root, 0o755)
	os.Symlink(filepath.Join(outside, "secret"), filepath.Join(root, "esc"))
	code, _, se := env.cli(t, "submit", tar, "--input-shared", "lab:esc", "--share", "lab="+root)
	if code == 0 || !strings.Contains(se, "escapes the share root") {
		t.Errorf("escape: %d %q", code, se)
	}
}
