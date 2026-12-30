//go:build unix

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestServeHTTPFlags(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	tok := writeFile(t, dir, "tok", "secret-token\n")
	wtok := writeFile(t, dir, "wtok", "worker-tok\n")
	vtok := writeFile(t, dir, "vtok", "view-tok\n")
	data := filepath.Join(dir, "data")
	base := []string{"--data-dir", data, "--listen", "127.0.0.1:0"}
	cases := []struct {
		name string
		args []string
		code int
		msg  string
	}{
		{"plaintext non-loopback dashboard", append(base, "--token-file", tok, "--http-addr", "0.0.0.0:8080"), 2, "refusing to serve the dashboard in plaintext"},
		{"plaintext lan dashboard", append(base, "--token-file", tok, "--http-addr", "192.168.1.5:8080"), 2, "refusing to serve the dashboard in plaintext"},
		{"no-auth with a non-loopback dashboard", append(base, "--insecure-no-auth", "--http-addr", "0.0.0.0:8080", "--allow-plaintext"), 2, "--insecure-no-auth only allows a loopback --http-addr"},
		{"bad address", append(base, "--token-file", tok, "--http-addr", "nonsense"), 2, "--http-addr"},
		{"empty address", append(base, "--token-file", tok, "--http-addr", ""), 2, "--no-http"},
		{"view token equals worker token", append(base, "--worker-token-file", wtok, "--submit-token-file", tok, "--view-token-file", wtok), 2, "view token must differ"},
		{"view token with no-auth", append(base, "--insecure-no-auth", "--view-token-file", vtok), 2, "conflicts"},
		{"missing view token file", append(base, "--token-file", tok, "--view-token-file", filepath.Join(dir, "nope")), 1, "token file"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, _, se := run(append([]string{"serve"}, c.args...)...)
			if code != c.code || !strings.Contains(se, c.msg) {
				t.Fatalf("code %d (want %d) stderr %q (want %q)", code, c.code, se, c.msg)
			}
		})
	}
	// accepted combinations
	var se bytes.Buffer
	if o, code := parseServe(append(base, "--token-file", tok), &se); o == nil || o.httpAddr != "127.0.0.1:8080" {
		t.Fatalf("default dashboard address: %v %d %s", o, code, se.String())
	}
	if o, _ := parseServe(append(base, "--token-file", tok, "--no-http"), &se); o == nil || o.httpAddr != "" {
		t.Errorf("--no-http: %+v", o)
	}
	if o, _ := parseServe(append(base, "--token-file", tok, "--http-addr", "0.0.0.0:8443", "--allow-plaintext"), &se); o == nil || o.httpAddr != "0.0.0.0:8443" {
		t.Errorf("--allow-plaintext dashboard: %+v", o)
	}
	if o, _ := parseServe(append(base, "--worker-token-file", wtok, "--submit-token-file", tok, "--view-token-file", vtok), &se); o == nil || o.cfg.ViewToken != "view-tok" {
		t.Errorf("view token: %+v", o)
	}
	t.Setenv("GPURUN_VIEW_TOKEN", "env-view")
	if o, _ := parseServe(append(base, "--token-file", tok), &se); o == nil || o.cfg.ViewToken != "env-view" {
		t.Errorf("view token from the environment: %+v", o)
	}
	if _, _, e := run("serve", "-h"); !strings.Contains(e, "--http-addr") || !strings.Contains(e, "--no-http") || !strings.Contains(e, "--view-token-file") {
		t.Errorf("usage lacks the dashboard flags: %q", e)
	}
}

// `gpurun serve` really serves the dashboard next to gRPC and stops both on SIGINT.
func TestServeRunsDashboard(t *testing.T) {
	clearEnv(t)
	freePort := func() string {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Skipf("cannot listen on loopback: %v", err)
		}
		defer l.Close()
		return l.Addr().String()
	}
	grpcAddr, httpAddr := freePort(), freePort()
	dir := t.TempDir()
	tok := writeFile(t, dir, "tok", "tok-"+filepath.Base(dir)+"\n")
	done := make(chan int, 1)
	var so, se bytes.Buffer
	go func() {
		done <- realMain([]string{"serve", "--data-dir", filepath.Join(dir, "data"), "--listen", grpcAddr, "--http-addr", httpAddr, "--token-file", tok}, &so, &se)
	}()
	base := "http://" + httpAddr
	var resp *http.Response
	var err error
	for i := 0; i < 100; i++ {
		if resp, err = http.Get(base + "/healthz"); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("dashboard never came up: %v\n%s", err, se.String())
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "ok\n" {
		t.Errorf("healthz: %q", b)
	}
	if resp, _ := http.Get(base + "/api/v1/summary"); resp.StatusCode != 401 {
		t.Errorf("summary without a token: %d", resp.StatusCode)
	}
	req, _ := http.NewRequest("GET", base+"/api/v1/summary", nil)
	req.Header.Set("Authorization", "Bearer tok-"+filepath.Base(dir))
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var sum struct {
		Server struct{ Store string }
	}
	json.NewDecoder(resp.Body).Decode(&sum)
	resp.Body.Close()
	if resp.StatusCode != 200 || sum.Server.Store != "sqlite" {
		t.Errorf("summary with the submit token: %d %+v", resp.StatusCode, sum)
	}
	syscall.Kill(syscall.Getpid(), syscall.SIGINT)
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("serve exited %d: %s", code, se.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatal("serve did not stop on SIGINT")
	}
	if _, err := http.Get(base + "/healthz"); err == nil {
		t.Error("the dashboard still answers after shutdown")
	}
}
