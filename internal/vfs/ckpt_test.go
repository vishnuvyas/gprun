package vfs

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"gpurun/internal/blobs"
)

func TestCkptDirIsEmptyOnFreshStart(t *testing.T) {
	l, err := Prepare(Spec{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ents, err := os.ReadDir(l.CkptDir())
	if err != nil || len(ents) != 0 {
		t.Fatalf("fresh /ckpt: %v %v", ents, err)
	}
	if filepath.Base(l.CkptDir()) != "ckpt" {
		t.Errorf("ckpt dir %s", l.CkptDir())
	}
	if l.CkptDir() == l.OutDir() {
		t.Error("/ckpt must not be /out (it is not collected as a result)")
	}
	// local mode (--in/--out) has one too
	l2, err := Prepare(Spec{Dir: t.TempDir(), LocalOut: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Close()
	if st, err := os.Stat(l2.CkptDir()); err != nil || !st.IsDir() {
		t.Errorf("local mode /ckpt: %v", err)
	}
}

func TestCkptDirPopulatedWithCopies(t *testing.T) {
	st, _ := blobs.Open(t.TempDir())
	d1, _, _ := st.PutFile(writeTemp(t, "weights-v1"))
	d2, _, _ := st.PutFile(writeTemp(t, "opt"))
	l, err := Prepare(Spec{
		Dir:       t.TempDir(),
		CkptStore: st,
		CkptFiles: []CkptFile{{Path: "model/weights.bin", Digest: d1}, {Path: "opt.state", Digest: d2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	p := filepath.Join(l.CkptDir(), "model", "weights.bin")
	if b, _ := os.ReadFile(p); string(b) != "weights-v1" {
		t.Fatalf("restored content %q", b)
	}
	// The guest may modify its files: the blob must stay intact, so they cannot be links to it.
	if err := os.WriteFile(p, []byte("MODIFIED"), 0o644); err != nil {
		t.Fatalf("restored file not writable: %v", err)
	}
	r, _ := st.Open(d1)
	defer r.Close()
	buf := make([]byte, 64)
	n, _ := r.Read(buf)
	if string(buf[:n]) != "weights-v1" {
		t.Errorf("blob changed through /ckpt: %q", buf[:n])
	}
	if b, _ := os.ReadFile(filepath.Join(l.CkptDir(), "opt.state")); string(b) != "opt" {
		t.Errorf("opt.state %q", b)
	}
}

func TestCkptPopulateRejectsBadInput(t *testing.T) {
	st, _ := blobs.Open(t.TempDir())
	d, _, _ := st.PutFile(writeTemp(t, "x"))
	cases := map[string][]CkptFile{
		"escape":    {{Path: "../x", Digest: d}},
		"absolute":  {{Path: "/x", Digest: d}},
		"duplicate": {{Path: "a", Digest: d}, {Path: "a", Digest: d}},
		"missing":   {{Path: "a", Digest: blobs.DigestBytes([]byte("nope"))}},
	}
	for name, files := range cases {
		if l, err := Prepare(Spec{Dir: t.TempDir(), CkptStore: st, CkptFiles: files}); err == nil {
			l.Close()
			t.Errorf("%s: accepted", name)
		}
	}
	if l, err := Prepare(Spec{Dir: t.TempDir(), CkptFiles: []CkptFile{{Path: "a", Digest: d}}}); err == nil {
		l.Close()
		t.Error("files without a store accepted")
	}
}

func TestJobDocResumeRendering(t *testing.T) {
	doc := JobDoc{JobID: "j", Resume: &ResumeDoc{CheckpointID: "ck3-ab", Seq: 3, Step: 300, Meta: json.RawMessage(`{"epoch":2}`)}}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	var back struct {
		Resume struct {
			CheckpointID string          `json:"checkpoint_id"`
			Seq, Step    uint64          `json:"seq"`
			Meta         json.RawMessage `json:"meta"`
		} `json:"resume"`
	}
	json.Unmarshal(b, &back)
	if back.Resume.CheckpointID != "ck3-ab" || string(back.Resume.Meta) != `{"epoch":2}` {
		t.Errorf("%s", b)
	}
	if b, _ := json.Marshal(JobDoc{}); json.Valid(b) && string(b) != "" {
		var m map[string]any
		json.Unmarshal(b, &m)
		if _, ok := m["resume"]; ok {
			t.Error("resume must be absent on a fresh start")
		}
	}
}

func writeTemp(t *testing.T, content string) string {
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}
