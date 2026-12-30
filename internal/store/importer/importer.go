// Package importer moves a legacy file-store data directory (jobs/<id>/job.json + events.dat/idx,
// state/bloblast.json) into another store.Store, once.
package importer

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"gpurun/internal/store"
	"gpurun/internal/store/filestore"
)

// Result summarizes an import.
type Result struct {
	Found    int    // jobs in the legacy directory
	Imported int    // jobs written to the destination (Found - Imported were already there)
	Events   int    // events written
	Blobs    int    // blob last-use entries added
	Renamed  string // where jobs/ went ("" if nothing was renamed)
}

// Legacy reports whether dataDir holds a legacy jobs/ directory with something in it.
func Legacy(dataDir string) bool {
	ents, err := os.ReadDir(filepath.Join(dataDir, "jobs"))
	return err == nil && len(ents) > 0
}

// ImportLegacy copies every job (record + events) and the blob last-use times from the file store
// under dataDir into dst, then renames jobs/ to jobs.imported-<YYYYMMDD> (and
// state/bloblast.json likewise). It never deletes the legacy data. It is idempotent and resumable:
// jobs already in dst are skipped (ImportJob is atomic per job), and the rename happens only after
// everything was copied, so an interrupted import simply continues on the next start.
func ImportLegacy(dataDir string, dst store.Store, log *slog.Logger, now time.Time) (Result, error) {
	var res Result
	if !Legacy(dataDir) {
		return res, nil
	}
	src, err := filestore.Open(dataDir)
	if err != nil {
		return res, fmt.Errorf("import: open legacy store: %w", err)
	}
	defer src.Close()
	recs, err := src.LoadJobs()
	if err != nil {
		return res, fmt.Errorf("import: read legacy jobs: %w", err)
	}
	res.Found = len(recs)
	log.Info("importing legacy job directory into the database", "dir", filepath.Join(dataDir, "jobs"), "jobs", len(recs))
	for i, rec := range recs {
		var evs []store.Event
		if _, err := src.ReadEvents(rec.ID(), 0, func(e store.Event) error {
			evs = append(evs, store.Event{Seq: e.Seq, Attempt: e.Attempt, JSON: append([]byte(nil), e.JSON...)})
			return nil
		}); err != nil {
			return res, fmt.Errorf("import: events of %s: %w", rec.ID(), err)
		}
		ok, err := dst.ImportJob(rec, evs)
		if err != nil {
			return res, fmt.Errorf("import: job %s: %w", rec.ID(), err)
		}
		if ok {
			res.Imported++
			res.Events += len(evs)
		}
		if (i+1)%1000 == 0 {
			log.Info("import progress", "jobs", i+1, "of", len(recs))
		}
	}
	use, err := src.LoadBlobUse()
	if err != nil {
		return res, err
	}
	have, err := dst.LoadBlobUse()
	if err != nil {
		return res, err
	}
	add := map[string]time.Time{}
	for d, t := range use {
		if _, ok := have[d]; !ok {
			add[d] = t
		}
	}
	if err := dst.TouchBlobs(add); err != nil {
		return res, fmt.Errorf("import: blob use: %w", err)
	}
	res.Blobs = len(add)
	if err := dst.Sync(); err != nil {
		return res, err
	}
	src.Close()
	stamp := now.UTC().Format("20060102")
	res.Renamed, err = renameAside(filepath.Join(dataDir, "jobs"), "jobs.imported-"+stamp)
	if err != nil {
		return res, err
	}
	if _, err := os.Stat(filepath.Join(dataDir, "state", "bloblast.json")); err == nil {
		if _, err := renameAside(filepath.Join(dataDir, "state", "bloblast.json"), "bloblast.json.imported-"+stamp); err != nil {
			return res, err
		}
	}
	log.Info("legacy import done", "jobs", res.Imported, "already_present", res.Found-res.Imported, "events", res.Events,
		"blobs", res.Blobs, "legacy_dir_now", res.Renamed)
	return res, nil
}

// renameAside renames path to a sibling called name (with -2, -3, ... if taken) and returns it.
func renameAside(path, name string) (string, error) {
	dir := filepath.Dir(path)
	target := filepath.Join(dir, name)
	for i := 2; ; i++ {
		if _, err := os.Lstat(target); os.IsNotExist(err) {
			break
		}
		target = filepath.Join(dir, fmt.Sprintf("%s-%d", name, i))
	}
	if err := os.Rename(path, target); err != nil {
		return "", fmt.Errorf("import: rename %s: %w", path, err)
	}
	return target, nil
}
