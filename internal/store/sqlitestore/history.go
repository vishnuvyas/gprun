package sqlitestore

import (
	"database/sql"
	"errors"
	"time"

	"google.golang.org/protobuf/proto"

	"gpurun/internal/pb"
	"gpurun/internal/store"
)

var _ store.HistoryStore = (*Store)(nil)

func nullMs(v int64) any {
	if v <= 0 {
		return nil
	}
	return v
}

// AddRun implements store.HistoryStore.
func (s *Store) AddRun(rec *store.RunRecord, keep int) error {
	if rec == nil || rec.JobID == "" || rec.PackageName == "" || rec.ActiveMs <= 0 {
		return errors.New("sqlitestore: AddRun needs a job id, a package name and a positive active time")
	}
	feat := []byte{}
	if rec.Features != nil {
		var err error
		if feat, err = proto.Marshal(rec.Features); err != nil {
			return err
		}
	}
	outcome := rec.Outcome
	if outcome == "" {
		outcome = "succeeded"
	}
	return s.do(func(tx *wtx) error {
		_, err := tx.ExecContext(tx.ctx, `INSERT INTO run_history (job_id, attempt, package_name, package_digest, wasm_sha256,
			worker_class, worker_name, features, input_bytes, active_ms, outcome, started_at, finished_at,
			prior_p50_ms, prior_p80_ms, prior_basis, prior_n, live25_ms, live50_ms, live75_ms)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (job_id, attempt) DO NOTHING`,
			rec.JobID, rec.Attempt, rec.PackageName, rec.PackageDigest, rec.WasmSHA256, rec.WorkerClass, rec.WorkerName,
			feat, rec.InputBytes, rec.ActiveMs, outcome, nanos(rec.StartedAt), nanos(rec.FinishedAt),
			rec.PriorP50Ms, rec.PriorP80Ms, rec.PriorBasis, rec.PriorN, nullMs(rec.Live[0]), nullMs(rec.Live[1]), nullMs(rec.Live[2]))
		if err != nil {
			return err
		}
		if keep > 0 {
			_, err = tx.ExecContext(tx.ctx, `DELETE FROM run_history WHERE package_name = ? AND id NOT IN (
				SELECT id FROM run_history WHERE package_name = ? ORDER BY finished_at DESC, id DESC LIMIT ?)`,
				rec.PackageName, rec.PackageName, keep)
		}
		return err
	})
}

// LoadRuns implements store.HistoryStore.
func (s *Store) LoadRuns(keep int) ([]*store.RunRecord, error) {
	if err := s.Sync0(); err != nil {
		return nil, err
	}
	q := `SELECT job_id, attempt, package_name, package_digest, wasm_sha256, worker_class, worker_name, features,
		input_bytes, active_ms, outcome, started_at, finished_at, prior_p50_ms, prior_p80_ms, prior_basis, prior_n,
		live25_ms, live50_ms, live75_ms FROM (
			SELECT *, ROW_NUMBER() OVER (PARTITION BY package_name ORDER BY finished_at DESC, id DESC) AS rn FROM run_history)`
	var args []any
	if keep > 0 {
		q += " WHERE rn <= ?"
		args = append(args, keep)
	}
	q += " ORDER BY finished_at, id"
	rows, err := s.rdb.Query(q, args...)
	if err != nil {
		return nil, s.wrapErr(err)
	}
	defer rows.Close()
	var out []*store.RunRecord
	for rows.Next() {
		r := &store.RunRecord{}
		var feat []byte
		var attempt int
		var started, finished int64
		var l25, l50, l75 sql.NullInt64
		if err := rows.Scan(&r.JobID, &attempt, &r.PackageName, &r.PackageDigest, &r.WasmSHA256, &r.WorkerClass, &r.WorkerName, &feat,
			&r.InputBytes, &r.ActiveMs, &r.Outcome, &started, &finished, &r.PriorP50Ms, &r.PriorP80Ms, &r.PriorBasis, &r.PriorN,
			&l25, &l50, &l75); err != nil {
			return nil, err
		}
		r.Attempt = uint32(attempt)
		r.StartedAt, r.FinishedAt = time.Unix(0, started), time.Unix(0, finished)
		r.Live = [3]int64{l25.Int64, l50.Int64, l75.Int64}
		if len(feat) > 0 {
			r.Features = &pb.EtaFeatures{}
			if err := proto.Unmarshal(feat, r.Features); err != nil {
				r.Features = nil // an unreadable feature blob must not hide the run itself
			}
		}
		out = append(out, r)
	}
	return out, s.wrapErr(rows.Err())
}
