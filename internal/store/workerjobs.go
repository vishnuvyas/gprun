package store

import (
	"strings"
	"time"

	"gpurun/internal/pb"
)

// JobCursor is a keyset position in the newest-first job order (created desc, id desc). Using the
// key of the last row instead of an offset keeps pages stable while jobs are inserted concurrently:
// a new job is newer than every cursor and never shifts what comes after it.
type JobCursor struct {
	Created time.Time
	ID      string
}

// WorkerJobsFilter selects the history of one worker: the jobs whose current (or final) worker is
// WorkerID, newest first. A job that moved between workers appears under the worker that holds or
// last held it; its earlier attempts are in JobInfo.attempt_history.
type WorkerJobsFilter struct {
	WorkerID string
	Statuses []pb.JobStatus // as persisted (PAUSED etc. included); empty = all
	GPU      *bool          // true = jobs that need a GPU slot, false = CPU-only; nil = both
	Text     string         // case-insensitive substring of the job id, name, package name or package digest
	Before   *JobCursor     // only jobs strictly older than this position (nil = from the newest)
	Limit    int            // 0 = 50
}

// WorkerJobsPage is one page of a worker's history.
type WorkerJobsPage struct {
	Records []*JobRecord // Info (without Spec) and Spec both set; Events is not filled
	// Total is the number of jobs matching the filter ignoring Before and Limit, or -1 when it was too
	// expensive to count (text/GPU filters over a very long history).
	Total int
}

// WorkerTotals are lifetime counts of finished jobs per outcome.
type WorkerTotals struct {
	Succeeded, Failed, Canceled uint64
}

// WorkerHistoryStore is implemented by every backend (the web dashboard needs it).
type WorkerHistoryStore interface {
	// QueryWorkerJobs returns one page of a worker's jobs, newest first.
	QueryWorkerJobs(f WorkerJobsFilter) (WorkerJobsPage, error)
	// WorkerTotals returns the finished-job counts of every worker id that has any.
	WorkerTotals() (map[string]WorkerTotals, error)
}

// MaxTotalScan bounds the rows scanned only to count text/GPU-filtered history.
const MaxTotalScan = 20000

// PackageName is the human name of a job's package: the manifest name (and version) the submitter
// recorded in the ETA features, else the package digest.
func PackageName(spec *pb.JobSpec) string {
	if f := spec.GetEta(); f != nil && f.PackageName != "" {
		if f.PackageVersion != "" {
			return f.PackageName + "@" + f.PackageVersion
		}
		return f.PackageName
	}
	return spec.GetPackage().GetDigest()
}

// NeedsGPU reports whether the job takes a GPU slot.
func NeedsGPU(spec *pb.JobSpec) bool { return spec.GetRequirements().GetGpu() }

// Match applies the Go-side parts of the filter (everything except worker, status and cursor, which
// the backends handle in their index) to a record.
func (f WorkerJobsFilter) Match(spec *pb.JobSpec, id string) bool {
	if f.GPU != nil && NeedsGPU(spec) != *f.GPU {
		return false
	}
	return MatchText(f.Text, id, spec)
}

// MatchText is the `q` search of the dashboard: case-insensitive substring of id, name, package name
// or package digest. An empty query matches everything.
func MatchText(q, id string, spec *pb.JobSpec) bool {
	if q == "" {
		return true
	}
	q = strings.ToLower(q)
	for _, s := range []string{id, spec.GetName(), PackageName(spec), spec.GetPackage().GetDigest()} {
		if strings.Contains(strings.ToLower(s), q) {
			return true
		}
	}
	return false
}

// WantsStatus reports whether st passes the status filter.
func (f WorkerJobsFilter) WantsStatus(st pb.JobStatus) bool {
	if len(f.Statuses) == 0 {
		return true
	}
	for _, s := range f.Statuses {
		if s == st {
			return true
		}
	}
	return false
}

// Older reports whether (created, id) is strictly after the cursor in newest-first order.
func (c *JobCursor) Older(created time.Time, id string) bool {
	if c == nil {
		return true
	}
	if !created.Equal(c.Created) {
		return created.Before(c.Created)
	}
	return id < c.ID
}
