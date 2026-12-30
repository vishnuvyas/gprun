package sqlitestore

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"testing/fstest"
)

func memDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/m.db")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

func version(t *testing.T, db *sql.DB) int {
	t.Helper()
	var v int
	if err := db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func tableExists(db *sql.DB, name string) bool {
	var n int
	db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?", name).Scan(&n)
	return n == 1
}

func TestEmbeddedMigrationsLoad(t *testing.T) {
	ms := Migrations()
	if len(ms) < 1 || ms[0].Version != 1 || ms[0].Name != "init" {
		t.Fatalf("%+v", ms)
	}
}

func TestMigrateV1ToFakeV2(t *testing.T) {
	ctx := context.Background()
	db := memDB(t)
	v1 := Migrations()
	from, to, err := migrate(ctx, db, v1)
	if err != nil || from != 0 || to != len(v1) {
		t.Fatalf("%d %d %v", from, to, err)
	}
	if version(t, db) != len(v1) || !tableExists(db, "jobs") {
		t.Fatal("v1 not applied")
	}
	if _, err := db.Exec("INSERT INTO blob_use VALUES ('d', 1)"); err != nil {
		t.Fatal(err)
	}
	// a later release adds a table and a column: existing rows are kept
	fake := fstest.MapFS{}
	for _, m := range v1 {
		fake["m/"+pad(m.Version)+"_"+m.Name+".sql"] = &fstest.MapFile{Data: []byte(m.SQL)}
	}
	fake["m/"+pad(len(v1)+1)+"_checkpoints.sql"] = &fstest.MapFile{Data: []byte(
		"CREATE TABLE checkpoints (job_id TEXT PRIMARY KEY, data BLOB);\nALTER TABLE jobs ADD COLUMN paused INTEGER NOT NULL DEFAULT 0;")}
	v2, err := loadMigrations(fake, "m")
	if err != nil {
		t.Fatal(err)
	}
	from, to, err = migrate(ctx, db, v2)
	if err != nil || from != len(v1) || to != len(v1)+1 {
		t.Fatalf("%d %d %v", from, to, err)
	}
	if version(t, db) != len(v1)+1 || !tableExists(db, "checkpoints") {
		t.Fatal("v2 not applied")
	}
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM blob_use").Scan(&n); err != nil || n != 1 {
		t.Fatalf("data lost: %d %v", n, err)
	}
	// running again is a no-op
	from, to, err = migrate(ctx, db, v2)
	if err != nil || from != to {
		t.Fatalf("%d %d %v", from, to, err)
	}
}

func pad(n int) string {
	return string([]byte{byte('0' + n/1000%10), byte('0' + n/100%10), byte('0' + n/10%10), byte('0' + n%10)})
}

func TestMigrateFailureRollsBack(t *testing.T) {
	ctx := context.Background()
	db := memDB(t)
	ms := []Migration{
		{1, "a", "CREATE TABLE a (x INTEGER);"},
		{2, "bad", "CREATE TABLE b (x INTEGER); INSERT INTO nonexistent VALUES (1);"},
	}
	_, to, err := migrate(ctx, db, ms)
	if err == nil || !strings.Contains(err.Error(), "0002_bad") || to != 1 {
		t.Fatalf("to=%d err=%v", to, err)
	}
	if version(t, db) != 1 || tableExists(db, "b") || !tableExists(db, "a") {
		t.Fatal("failed migration must leave version 1 and none of its statements")
	}
}

func TestMigrateRefusesNewerDatabase(t *testing.T) {
	ctx := context.Background()
	db := memDB(t)
	if _, _, err := migrate(ctx, db, []Migration{{1, "a", "CREATE TABLE a (x INTEGER);"}, {2, "b", "CREATE TABLE b (x INTEGER);"}}); err != nil {
		t.Fatal(err)
	}
	_, _, err := migrate(ctx, db, []Migration{{1, "a", "CREATE TABLE a (x INTEGER);"}})
	if err == nil || !strings.Contains(err.Error(), "newer than this gpurun") {
		t.Fatalf("%v", err)
	}
}

func TestLoadMigrationsValidation(t *testing.T) {
	cases := map[string]fstest.MapFS{
		"gap":       {"m/0001_a.sql": {Data: []byte("")}, "m/0003_c.sql": {Data: []byte("")}},
		"duplicate": {"m/0001_a.sql": {Data: []byte("")}, "m/0001_b.sql": {Data: []byte("")}},
		"bad name":  {"m/1_a.sql": {Data: []byte("")}},
		"from 2":    {"m/0002_a.sql": {Data: []byte("")}},
	}
	for name, fsys := range cases {
		if _, err := loadMigrations(fsys, "m"); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}
