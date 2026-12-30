// Package store defines the narrow persistence interface of the gpurun server (job records, per-job
// event logs, blob last-use times) and its helpers. Backends: internal/store/sqlitestore (default)
// and internal/store/filestore (the original one-directory-per-job layout, deprecated). The shared
// conformance suite in internal/store/storetest runs against every backend.
//
// What the server keeps in memory (the job table, the scheduling queue) is rebuilt from the store
// at start, so everything the server must remember across a restart goes through this interface.
package store

import (
	"errors"
	"time"

	"gpurun/internal/pb"
)

// ErrNotFound is returned for a job that does not exist.
var ErrNotFound = errors.New("store: not found")

// ErrClosed is returned by operations on a closed store.
var ErrClosed = errors.New("store: closed")

// JobRecord is everything the server persists about one job. The scalar fields of Info (status,
// priority, created, finished, worker_name, ...) are also kept in indexed columns by backends that
// have them; Info is the source of truth for the rest of what the API shows.
type JobRecord struct {
	// Info is the job as the API shows it. Info.Spec is ignored on write (Spec is stored once) and
	// nil on read; callers reattach Spec when they need a full JobInfo.
	Info *pb.JobInfo
	// Spec is the resolved submission (defaults applied). Immutable after the first PutJob.
	Spec *pb.JobSpec

	// Server-private scheduling state.
	WorkerID    string
	Attempt     uint32 // attempt number of the current (or next) offer
	Offered     bool
	Lost        int // attempts abandoned because the worker was lost while running
	MaxAttempts int
	CancelReq   bool

	// Events is the number of stored events (filled on read, ignored on write).
	Events uint64
}

// ID is the job id.
func (r *JobRecord) ID() string { return r.Info.GetJobId() }

// Event is one entry of a job's event log. Seq is gapless per job, starting at 1.
type Event struct {
	Seq     uint64
	Attempt uint32
	JSON    []byte
}

// ListFilter selects jobs for ListJobs. The default order is newest first (created desc, id desc).
type ListFilter struct {
	Statuses   []pb.JobStatus // empty = all
	NamePrefix string         // prefix of Spec.Name
	Queue      bool           // only QUEUED jobs, in scheduling order (priority desc, created asc, id asc); Statuses is ignored
	Limit      int            // 0 = no limit
	Offset     int
}

// Stats is a cheap summary of the store, for `gpurun db-check` and tests.
type Stats struct {
	Backend       string
	SchemaVersion int // 0 for backends without a schema
	Jobs          int
	JobsByStatus  map[pb.JobStatus]int
	Events        uint64
	BlobUse       int
}

// Store is the server's persistence. All methods are safe for concurrent use.
//
// Durability: PutJob, DeleteJobs and ImportJob return only after the change is durable (survives a
// crash of the process, and of the machine for backends that fsync). AppendEvent returns the event's
// seq immediately and may complete later (group commit); every PutJob also makes the events appended
// before it durable, and Sync waits for everything outstanding. A crash can therefore lose only the
// newest events of a job whose state has not been persisted since, never a persisted state.
type Store interface {
	WorkerHistoryStore

	// PutJob inserts or replaces the record of a job (Spec is written on the first call only).
	PutJob(rec *JobRecord) error
	GetJob(id string) (*JobRecord, error) // ErrNotFound
	// LoadJobs returns every job, oldest first (created asc, id asc), with Events filled.
	LoadJobs() ([]*JobRecord, error)
	ListJobs(f ListFilter) ([]*JobRecord, error)
	// ImportJob writes a complete job with its events (replacing nothing): it reports false and does
	// nothing when the job already exists, so imports are idempotent and resumable.
	ImportJob(rec *JobRecord, events []Event) (bool, error)

	// AppendEvent stores one event and returns its seq. The job's record need not exist yet.
	AppendEvent(jobID string, attempt uint32, js []byte) (uint64, error)
	// ReadEvents calls fn for every stored event with seq > after, in order, and returns the last
	// seq delivered. ErrNotFound if the job has no record and no events.
	ReadEvents(jobID string, after uint64, fn func(Event) error) (uint64, error)
	EventCount(jobID string) (uint64, error)

	// DeleteJobs removes jobs and their events (missing ids are ignored).
	DeleteJobs(ids []string) error
	// PruneFinished deletes terminal jobs whose finished time is before cutoff, in batches of at
	// most batch jobs per transaction, and returns the deleted ids.
	PruneFinished(cutoff time.Time, batch int) ([]string, error)
	// ReferencedDigests lists every blob digest referenced by a stored job (package, inputs,
	// outputs), without duplicates: the blob GC keeps these.
	ReferencedDigests() ([]string, error)
	// BlobReferenced reports whether any stored job references the digest (package, input or output):
	// the web dashboard serves only such blobs.
	BlobReferenced(digest string) (bool, error)

	// LoadBlobUse returns the recorded last-use time of every blob; TouchBlobs upserts some of
	// them and ForgetBlobs removes entries.
	LoadBlobUse() (map[string]time.Time, error)
	TouchBlobs(m map[string]time.Time) error
	ForgetBlobs(digests []string) error

	// Sync waits until every write accepted so far is durable.
	Sync() error
	Stats() (Stats, error)
	Close() error
}
