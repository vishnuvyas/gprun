// Package submit is the submitter-side client library for a gpurun server (DIST.md): it
// uploads packages and inputs as content-addressed blobs, submits jobs, watches their events,
// and downloads their outputs safely.
package submit

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"

	"gpurun/internal/pb"
	"gpurun/internal/rpcauth"
)

// Options configure Dial.
type Options struct {
	Addr     string      // host:port
	Token    string      // submit token ("" = send none)
	TLS      *tls.Config // nil with Insecure=false: system-roots TLS
	Insecure bool        // plaintext transport; must be explicit
	// DialOptions are appended to the dial options (tests: bufconn dialer).
	DialOptions []grpc.DialOption
}

// Client talks to the Jobs and Blobs services of one server. Safe for concurrent use.
type Client struct {
	conn  *grpc.ClientConn
	jobs  pb.JobsClient
	blobs pb.BlobsClient

	// OnUpload, if set, is called after each UploadFile/UploadBytes with whether the bytes had
	// to be sent (false: the server already had the blob).
	OnUpload func(name string, ref *pb.BlobRef, uploaded bool)
	// OnProgress, if set, is called during an upload/download with bytes done so far.
	OnProgress func(name string, done, total uint64)
}

// Retry tuning (variables so tests can shrink them).
var (
	retryMax     = 6
	retryInitial = 200 * time.Millisecond
	retryCap     = 5 * time.Second
)

// Dial creates a client. Connections are established lazily by gRPC.
func Dial(ctx context.Context, o Options) (*Client, error) {
	if o.Addr == "" && len(o.DialOptions) == 0 {
		return nil, errors.New("submit: server address is required")
	}
	var creds credentials.TransportCredentials
	if o.Insecure {
		creds = insecure.NewCredentials()
	} else {
		cfg := o.TLS
		if cfg == nil {
			cfg = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		creds = credentials.NewTLS(cfg)
	}
	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(creds),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: 30 * time.Second, Timeout: 20 * time.Second, PermitWithoutStream: true}),
	}
	if o.Token != "" {
		opts = append(opts, grpc.WithPerRPCCredentials(rpcauth.ClientCreds(o.Token, !o.Insecure)))
	}
	opts = append(opts, o.DialOptions...)
	conn, err := grpc.NewClient(o.Addr, opts...)
	if err != nil {
		return nil, fmt.Errorf("submit: dial %s: %w", o.Addr, err)
	}
	return New(conn), nil
}

// New wraps an existing connection (the caller's Close closes it).
func New(conn *grpc.ClientConn) *Client {
	return &Client{conn: conn, jobs: pb.NewJobsClient(conn), blobs: pb.NewBlobsClient(conn)}
}

// Close closes the connection.
func (c *Client) Close() error { return c.conn.Close() }

// Submit queues a job; every blob it references must already be uploaded.
// It is not retried (it is not idempotent).
func (c *Client) Submit(ctx context.Context, spec *pb.JobSpec) (string, error) {
	r, err := c.jobs.Submit(ctx, &pb.SubmitRequest{Spec: spec})
	if err != nil {
		return "", err
	}
	return r.GetJobId(), nil
}

// Get returns one job.
func (c *Client) Get(ctx context.Context, jobID string) (*pb.JobInfo, error) {
	var out *pb.JobInfo
	err := retry(ctx, func() (err error) {
		out, err = c.jobs.Get(ctx, &pb.JobRef{JobId: jobID})
		return err
	})
	return out, err
}

// List returns jobs, newest first.
func (c *Client) List(ctx context.Context, statuses []pb.JobStatus, limit uint32, namePrefix string) ([]*pb.JobInfo, error) {
	var out *pb.ListResponse
	err := retry(ctx, func() (err error) {
		out, err = c.jobs.List(ctx, &pb.ListRequest{Statuses: statuses, Limit: limit, NamePrefix: namePrefix})
		return err
	})
	if err != nil {
		return nil, err
	}
	return out.GetJobs(), nil
}

// Cancel requests cancellation and returns the status after the request.
func (c *Client) Cancel(ctx context.Context, jobID string) (pb.JobStatus, error) {
	r, err := c.jobs.Cancel(ctx, &pb.JobRef{JobId: jobID})
	if err != nil {
		return 0, err
	}
	return r.GetStatus(), nil
}

// Pause asks the job's worker to block the guest at its next host call. timeoutS > 0 makes the
// worker give up (the job runs on) if the guest has not reached one by then. It returns the status
// after the request (PAUSING, or PAUSED when it already was).
func (c *Client) Pause(ctx context.Context, jobID string, timeoutS uint32) (pb.JobStatus, error) {
	r, err := c.jobs.Pause(ctx, &pb.PauseRequest{JobId: jobID, TimeoutS: timeoutS})
	if err != nil {
		return 0, err
	}
	return r.GetStatus(), nil
}

// Resume undoes Pause and returns the status after the request.
func (c *Client) Resume(ctx context.Context, jobID string) (pb.JobStatus, error) {
	r, err := c.jobs.Resume(ctx, &pb.JobRef{JobId: jobID})
	if err != nil {
		return 0, err
	}
	return r.GetStatus(), nil
}

// Checkpoint asks the running guest for a checkpoint at its next safe point. With waitS > 0 it
// waits that long for the commit (the response's Checkpoint is set when it arrived in time).
func (c *Client) Checkpoint(ctx context.Context, jobID string, waitS uint32) (*pb.CheckpointJobResponse, error) {
	return c.jobs.Checkpoint(ctx, &pb.CheckpointJobRequest{JobId: jobID, WaitTimeoutS: waitS})
}

// Checkpoints lists the checkpoints the server holds for a job, oldest first.
func (c *Client) Checkpoints(ctx context.Context, jobID string) ([]*pb.CheckpointRef, error) {
	var out *pb.CheckpointsResponse
	err := retry(ctx, func() (err error) {
		out, err = c.jobs.Checkpoints(ctx, &pb.JobRef{JobId: jobID})
		return err
	})
	if err != nil {
		return nil, err
	}
	return out.GetCheckpoints(), nil
}

// SetPriority changes a job's priority (see pb.PriorityMode). It is not retried: an add is not
// idempotent.
func (c *Client) SetPriority(ctx context.Context, jobID string, mode pb.PriorityMode, value int32) (*pb.SetPriorityResponse, error) {
	return c.jobs.SetPriority(ctx, &pb.SetPriorityRequest{JobId: jobID, Mode: mode, Value: value})
}

// Migrate asks the server to move a running job to another worker through a checkpoint. It returns
// once the stop was requested (progress is in the job's events and JobInfo.migration). Not retried.
func (c *Client) Migrate(ctx context.Context, req *pb.MigrateRequest) (*pb.MigrateResponse, error) {
	return c.jobs.Migrate(ctx, req)
}

// DrainWorker stops offering work to a worker and, with req.Migrate, moves its migratable jobs away
// (or, with req.Undrain, ends a drain).
func (c *Client) DrainWorker(ctx context.Context, req *pb.DrainWorkerRequest) (*pb.DrainWorkerResponse, error) {
	return c.jobs.DrainWorker(ctx, req)
}

// EtaReport asks the server how its runtime estimates compared with what the finished runs took
// (pkg "" = every package).
func (c *Client) EtaReport(ctx context.Context, pkg string) (*pb.EtaReportResponse, error) {
	var out *pb.EtaReportResponse
	err := retry(ctx, func() (err error) {
		out, err = c.jobs.EtaReport(ctx, &pb.EtaReportRequest{Package: pkg})
		return err
	})
	return out, err
}

// Workers lists registered workers.
func (c *Client) Workers(ctx context.Context) ([]*pb.WorkerInfo, error) {
	var out *pb.WorkersResponse
	err := retry(ctx, func() (err error) {
		out, err = c.jobs.Workers(ctx, &pb.WorkersRequest{})
		return err
	})
	if err != nil {
		return nil, err
	}
	return out.GetWorkers(), nil
}

// Watch replays the job's events with seq > fromSeq, then (follow) streams live ones until the
// job is terminal. fn is called once per event in order; returning an error stops the watch
// with that error. A broken stream (UNAVAILABLE) is resumed from the last delivered seq.
func (c *Client) Watch(ctx context.Context, jobID string, fromSeq uint64, follow bool, fn func(*pb.JobEvent) error) error {
	last := fromSeq
	fails := 0
	for {
		progressed, err := c.watchOnce(ctx, jobID, &last, follow, fn)
		if err == nil {
			return nil
		}
		var cbErr callbackError
		if errors.As(err, &cbErr) {
			return cbErr.err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if status.Code(err) != codes.Unavailable {
			return err
		}
		if progressed {
			fails = 0
		}
		fails++
		if fails > retryMax {
			return err
		}
		if err := sleepCtx(ctx, backoff(fails)); err != nil {
			return err
		}
	}
}

type callbackError struct{ err error }

func (e callbackError) Error() string { return e.err.Error() }

func (c *Client) watchOnce(ctx context.Context, jobID string, last *uint64, follow bool, fn func(*pb.JobEvent) error) (progressed bool, err error) {
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	st, err := c.jobs.Watch(sctx, &pb.WatchRequest{JobId: jobID, FromSeq: *last, Follow: follow})
	if err != nil {
		return false, err
	}
	for {
		ev, err := st.Recv()
		if errors.Is(err, io.EOF) {
			return progressed, nil
		}
		if err != nil {
			return progressed, err
		}
		if ev.GetSeq() != 0 && ev.GetSeq() <= *last {
			continue // already delivered before a resume
		}
		if ev.GetSeq() > *last {
			*last = ev.GetSeq()
		}
		progressed = true
		if err := fn(ev); err != nil {
			return progressed, callbackError{err}
		}
	}
}

// retry runs fn, retrying UNAVAILABLE with exponential backoff.
func retry(ctx context.Context, fn func() error) error {
	var err error
	for i := 0; ; i++ {
		if err = fn(); err == nil || status.Code(err) != codes.Unavailable || i >= retryMax {
			return err
		}
		if e := sleepCtx(ctx, backoff(i+1)); e != nil {
			return e
		}
	}
}

func backoff(n int) time.Duration {
	d := retryInitial << (n - 1)
	if d > retryCap || d <= 0 {
		d = retryCap
	}
	return d
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
