package client

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"google.golang.org/protobuf/proto"

	"gpurun/internal/pb"
)

// spool keeps finished-but-unacknowledged job results on disk (one proto-marshaled JobResult per
// file; the output blobs it names stay in the local blob store, which protects them from GC).
type spool struct{ dir string }

func (s spool) path(k jobKey) string {
	return filepath.Join(s.dir, fmt.Sprintf("%s-%d.result", k.id, k.attempt))
}

// put writes the result atomically.
func (s spool) put(res *pb.JobResult) error {
	b, err := proto.Marshal(res)
	if err != nil {
		return err
	}
	p := s.path(keyOf(res))
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func (s spool) remove(k jobKey) { os.Remove(s.path(k)) }

// load returns every readable spooled result; corrupt files are removed.
func (s spool) load(log *slog.Logger) []*pb.JobResult {
	ents, _ := os.ReadDir(s.dir)
	var out []*pb.JobResult
	for _, e := range ents {
		p := filepath.Join(s.dir, e.Name())
		if strings.HasSuffix(e.Name(), ".tmp") {
			os.Remove(p)
			continue
		}
		if !strings.HasSuffix(e.Name(), ".result") {
			continue
		}
		b, err := os.ReadFile(p)
		res := &pb.JobResult{}
		if err == nil {
			err = proto.Unmarshal(b, res)
		}
		if err != nil || res.JobId == "" {
			log.Warn("dropping corrupt spooled result", "file", e.Name(), "err", err)
			os.Remove(p)
			continue
		}
		out = append(out, res)
	}
	return out
}

func keyOf(r *pb.JobResult) jobKey { return jobKey{r.JobId, r.Attempt} }
