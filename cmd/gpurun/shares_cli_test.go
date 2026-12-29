package main

import (
	"bytes"
	"path/filepath"
	"testing"

	"gpurun/internal/pb"
)

func TestClientShareFlags(t *testing.T) {
	clearEnv(t)
	a, b := t.TempDir(), t.TempDir()
	var se bytes.Buffer
	o, code := parseClient([]string{"--server", "h:1", "--insecure", "--share", "lab-nfs=" + a, "--share", "scratch=" + b}, &se)
	if o == nil {
		t.Fatalf("code %d %s", code, se.String())
	}
	if len(o.cfg.Shares) != 2 || o.cfg.Shares["lab-nfs"] != a || o.cfg.Shares["scratch"] != b {
		t.Fatalf("shares: %v", o.cfg.Shares)
	}
	for name, args := range map[string][]string{
		"no path":      {"--share", "lab"},
		"empty name":   {"--share", "=" + a},
		"bad name":     {"--share", "a/b=" + a},
		"dup":          {"--share", "x=" + a, "--share", "x=" + b},
		"missing dir":  {"--share", "x=" + filepath.Join(a, "nope")},
		"path as name": {"--share", a + "=" + a},
	} {
		se.Reset()
		if o, code := parseClient(append([]string{"--server", "h:1", "--insecure"}, args...), &se); o != nil || code != 2 {
			t.Errorf("%s: accepted (code %d)", name, code)
		}
	}
}

func TestSubmitSharedFlags(t *testing.T) {
	clearEnv(t)
	d := t.TempDir()
	var se bytes.Buffer
	o, code := parseSubmit([]string{"--server", "h:1", "p.tar", "--input-shared", "lab:data/a.bin=in/a", "--input-shared", "lab:b.bin",
		"--share", "lab=" + d, "--verify", "full", "--input-shared-fallback"}, &se)
	if o == nil {
		t.Fatalf("code %d %s", code, se.String())
	}
	if len(o.inputs) != 2 || o.inputs[0].Root != "lab" || o.inputs[0].Rel != "data/a.bin" || o.inputs[0].Guest != "in/a" ||
		o.inputs[1].Guest != "b.bin" || !o.fallback || o.verify != "full" {
		t.Fatalf("opts: %+v", o)
	}
	for name, args := range map[string][]string{
		"host path root":      {"--input-shared", "/mnt/lab:f"},
		"abs rel":             {"--input-shared", "lab:/f"},
		"dotdot guest":        {"--input-shared", "lab:f=../g"},
		"fallback/noshare":    {"--input-shared", "lab:f", "--input-shared-fallback"},
		"verify auto/noshare": {"--input-shared", "lab:f", "--verify", "auto"},
		"bad policy":          {"--input-shared", "lab:f", "--verify", "x"},
		"orphan flag":         {"--share", "lab=" + d},
	} {
		se.Reset()
		if o, code := parseSubmit(append([]string{"--server", "h:1", "p.tar"}, args...), &se); o != nil || code != 2 {
			t.Errorf("%s: accepted (code %d)", name, code)
		}
	}
	// without --share: locator only; verify defaults to stat, none is allowed
	o, _ = parseSubmit([]string{"--server", "h:1", "p.tar", "--input-shared", "lab:f", "--verify", "none"}, &se)
	if o == nil {
		t.Fatal("verify none without --share refused")
	}
	if p, err := parseVerify("none"); err != nil || p != pb.VerifyPolicy_VERIFY_NONE {
		t.Fatal(p, err)
	}
}
