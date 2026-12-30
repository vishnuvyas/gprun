package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gpurun/internal/pb"
	"gpurun/internal/store/sqlitestore"
	"gpurun/internal/store/storetest"
)

func TestDBCheckAndBackup(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "gpurun.db")
	s, err := sqlitestore.Open(db, sqlitestore.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		if err := s.PutJob(storetest.Rec(id, 0, pb.JobStatus_QUEUED, 0)); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()

	var out, errb bytes.Buffer
	if code := realMain([]string{"db-check", "--data-dir", dir}, &out, &errb); code != 0 {
		t.Fatalf("%d %s %s", code, out.String(), errb.String())
	}
	for _, want := range []string{"integrity     ok", fmt.Sprintf("schema        version %d", sqlitestore.SchemaVersion()), "jobs", "wal"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q in:\n%s", want, out.String())
		}
	}
	bak := filepath.Join(dir, "bak.db")
	out.Reset()
	if code := realMain([]string{"db-check", "--db", db, "--quick", "--backup-to", bak}, &out, &errb); code != 0 {
		t.Fatalf("%d %s", code, errb.String())
	}
	if st, err := os.Stat(bak); err != nil || st.Size() == 0 {
		t.Fatal("backup not written")
	}
	errb.Reset()
	if code := realMain([]string{"db-check", "--db", db, "--backup-to", bak}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "already exists") {
		t.Fatalf("overwriting a backup must fail: %d %s", code, errb.String())
	}
	// a file that is not a database
	bad := filepath.Join(dir, "bad.db")
	os.WriteFile(bad, bytes.Repeat([]byte("garbage "), 1000), 0o644)
	out.Reset()
	errb.Reset()
	if code := realMain([]string{"db-check", "--db", bad}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "not a SQLite database") {
		t.Fatalf("%d %s %s", code, out.String(), errb.String())
	}
	// usage
	if code := realMain([]string{"db-check"}, &out, &errb); code != 2 {
		t.Fatal(code)
	}
	if code := realMain([]string{"db-check", "--db", filepath.Join(dir, "missing.db")}, &out, &errb); code != 1 {
		t.Fatal(code)
	}
}

func TestServeStoreFlags(t *testing.T) {
	var se bytes.Buffer
	if o, code := parseServe([]string{"--data-dir", "D", "--insecure-no-auth", "--listen", "127.0.0.1:0"}, &se); o == nil {
		t.Fatalf("%d %s", code, se.String())
	} else if o.cfg.Store != "sqlite" || o.cfg.DBSynchronous != "FULL" || o.cfg.DBPath != "" {
		t.Fatalf("defaults: %+v", o.cfg)
	}
	o, _ := parseServe([]string{"--data-dir", "D", "--insecure-no-auth", "--listen", "127.0.0.1:0", "--db-path", "/x/y.db", "--db-sync", "normal"}, &se)
	if o == nil || o.cfg.DBPath != "/x/y.db" || o.cfg.DBSynchronous != "NORMAL" {
		t.Fatalf("%+v", o)
	}
	if o, _ := parseServe([]string{"--data-dir", "D", "--insecure-no-auth", "--listen", "127.0.0.1:0", "--store", "files"}, &se); o == nil || o.cfg.Store != "files" {
		t.Fatal("files store")
	}
	for _, bad := range [][]string{{"--store", "mysql"}, {"--store", "files", "--db-path", "x"}, {"--db-sync", "off"}} {
		se.Reset()
		args := append([]string{"--data-dir", "D", "--insecure-no-auth", "--listen", "127.0.0.1:0"}, bad...)
		if o, code := parseServe(args, &se); o != nil || code != 2 {
			t.Fatalf("%v: %v %d %s", bad, o, code, se.String())
		}
	}
}
