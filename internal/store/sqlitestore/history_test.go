package sqlitestore

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"gpurun/internal/pb"
	"gpurun/internal/store"
)

func run(pkg string, i int, base time.Time) *store.RunRecord {
	return &store.RunRecord{
		JobID: fmt.Sprintf("%s-%03d", pkg, i), Attempt: 1, PackageName: pkg, PackageDigest: "sha256:aa", WasmSHA256: "ff",
		WorkerClass: "cpu:arm64/10", WorkerName: "w1", InputBytes: uint64(1000 * (i + 1)), ActiveMs: int64(100 * (i + 1)),
		StartedAt: base.Add(time.Duration(i) * time.Minute), FinishedAt: base.Add(time.Duration(i)*time.Minute + time.Second),
		Features:   &pb.EtaFeatures{Version: 1, PackageName: pkg, InputBytes: uint64(1000 * (i + 1)), Numeric: map[string]float64{"p.n": float64(i)}},
		PriorP50Ms: 90, PriorP80Ms: 140, PriorBasis: "heuristic", PriorN: 0, Live: [3]int64{0, 120, 110},
	}
}

func TestRunHistoryRoundTripAndRetention(t *testing.T) {
	dir := t.TempDir()
	s := factory(t, dir).(*Store)
	base := time.Now().Add(-time.Hour)
	for i := 0; i < 12; i++ {
		if err := s.AddRun(run("a", i, base), 5); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 3; i++ {
		if err := s.AddRun(run("b", i, base), 5); err != nil {
			t.Fatal(err)
		}
	}
	// re-delivering a result must not duplicate the run
	if err := s.AddRun(run("b", 2, base), 5); err != nil {
		t.Fatal(err)
	}
	runs, err := s.LoadRuns(0)
	if err != nil {
		t.Fatal(err)
	}
	per := map[string][]*store.RunRecord{}
	for _, r := range runs {
		per[r.PackageName] = append(per[r.PackageName], r)
	}
	if len(per["a"]) != 5 || len(per["b"]) != 3 {
		t.Fatalf("retention keeps the newest 5 per package: a=%d b=%d", len(per["a"]), len(per["b"]))
	}
	if per["a"][0].JobID != "a-007" || per["a"][4].JobID != "a-011" {
		t.Errorf("kept the wrong runs: %s .. %s", per["a"][0].JobID, per["a"][4].JobID)
	}
	r := per["a"][4]
	if r.ActiveMs != 1200 || r.InputBytes != 12000 || r.WorkerClass != "cpu:arm64/10" || r.PriorP50Ms != 90 || r.PriorBasis != "heuristic" ||
		r.Live != [3]int64{0, 120, 110} || r.Features.GetNumeric()["p.n"] != 11 || r.Features.GetPackageName() != "a" || r.Outcome != "succeeded" {
		t.Errorf("%+v", r)
	}
	if got, err := s.LoadRuns(2); err != nil || len(got) != 4 {
		t.Errorf("LoadRuns(2) = %d runs, %v", len(got), err)
	}
	if err := s.AddRun(&store.RunRecord{JobID: "x"}, 5); err == nil {
		t.Error("an incomplete record was accepted")
	}
	// survives a restart; the keep limit can shrink at the next write
	s.Close()
	s = factory(t, dir).(*Store)
	defer s.Close()
	if got, _ := s.LoadRuns(0); len(got) != 8 {
		t.Fatalf("after restart: %d runs", len(got))
	}
	if err := s.AddRun(run("a", 99, base), 2); err != nil {
		t.Fatal(err)
	}
	got, _ := s.LoadRuns(0)
	n := 0
	for _, r := range got {
		if r.PackageName == "a" {
			n++
		}
	}
	if n != 2 {
		t.Errorf("shrinking the limit: %d runs of a", n)
	}
}

// A v1 database (jobs, events, blob use) written by the previous release opens, is upgraded to v2
// with its data intact, and then keeps history.
func TestUpgradeV1DatabaseAddsRunHistory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gpurun.db")
	all := Migrations()
	if len(all) < 2 || all[1].Name != "run_history" {
		t.Fatalf("migration 2 should be run_history: %+v", all)
	}
	v1, err := Open(path, Options{Migrations: all[:1]})
	if err != nil {
		t.Fatal(err)
	}
	rec := &store.JobRecord{Spec: &pb.JobSpec{Name: "old"}, Info: &pb.JobInfo{JobId: "old-1", Status: pb.JobStatus_SUCCEEDED}}
	if err := v1.PutJob(rec); err != nil {
		t.Fatal(err)
	}
	if err := v1.TouchBlobs(map[string]time.Time{"sha256:x": time.Unix(5, 0)}); err != nil {
		t.Fatal(err)
	}
	var ver int
	v1.rdb.QueryRow("PRAGMA user_version").Scan(&ver)
	if ver != 1 {
		t.Fatalf("version %d", ver)
	}
	v1.Close()

	s, err := Open(path, Options{})
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	defer s.Close()
	s.rdb.QueryRow("PRAGMA user_version").Scan(&ver)
	if ver != len(all) {
		t.Fatalf("version %d want %d", ver, len(all))
	}
	if got, err := s.GetJob("old-1"); err != nil || got.Spec.GetName() != "old" {
		t.Errorf("job lost in the upgrade: %v %v", got, err)
	}
	if m, _ := s.LoadBlobUse(); len(m) != 1 {
		t.Errorf("blob use lost: %v", m)
	}
	if runs, err := s.LoadRuns(0); err != nil || len(runs) != 0 {
		t.Errorf("fresh history should be empty: %v %v", runs, err)
	}
	if err := s.AddRun(run("a", 0, time.Now()), 200); err != nil {
		t.Fatal(err)
	}
	if runs, _ := s.LoadRuns(0); len(runs) != 1 {
		t.Error("history not writable after the upgrade")
	}
}
