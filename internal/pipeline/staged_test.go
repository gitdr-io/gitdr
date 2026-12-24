package pipeline

import (
	"context"
	"io"
	"strings"
	"testing"

	"gitdr.io/gitdr/internal/crypto"
	"gitdr.io/gitdr/internal/dest"
)

// writtenKeys is a store that keeps the keys written to it, in order.
type writtenKeys struct {
	stubDest
	keys []string
}

func (w *writtenKeys) PutImmutable(_ context.Context, key string, r io.Reader, size int64, _ dest.Retention) (dest.PutResult, error) {
	if _, err := io.Copy(io.Discard, r); err != nil {
		return dest.PutResult{}, err
	}
	w.keys = append(w.keys, key)
	return dest.PutResult{Key: key, Size: size}, nil
}

// An artifact that has no SHA-256 is neither stored nor recorded, and neither is anything of the copy it
// belongs to. The error names it.
func TestNothingIsStoredWithoutItsChecksum(t *testing.T) {
	good := crypto.SHA256Bytes([]byte("bundle"))
	for _, tc := range []struct{ name, sha string }{
		{"none", ""},
		{"a digit short", good[:63]},
		{"a digit long", good + "0"},
		{"not hex", strings.Repeat("g", 64)},
		{"with a space around it", " " + good[:63]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, progress := &writtenKeys{}, &copyProgress{}
			err := (&backupRun{dst: d}).store(context.Background(), []*stagedArtifact{
				{kind: "bundle", key: "r/2026-06-13/r.bundle", data: []byte("bundle"), size: 6, sha: good},
				{kind: "meta", key: "r/2026-06-13/r.meta.json", data: []byte("{}"), size: 2, sha: tc.sha},
			}, dest.Retention{}, progress)
			if err == nil || !strings.Contains(err.Error(), "r/2026-06-13/r.meta.json has no checksum") {
				t.Errorf("err = %v, want one that names the artifact without a checksum", err)
			}
			if len(d.keys) != 0 || len(progress.written()) != 0 {
				t.Errorf("stored %v and recorded %v", d.keys, progress.written())
			}
			if line, err := sha256sumLine(tc.sha, "r.bundle"); err == nil || !strings.Contains(err.Error(), "r.bundle") {
				t.Errorf("a checksum file was made of it: %q, %v", line, err)
			}
		})
	}

	// With them, each is stored in the order given and recorded with what it was given.
	d, progress := &writtenKeys{}, &copyProgress{}
	if err := (&backupRun{dst: d}).store(context.Background(), []*stagedArtifact{
		{kind: "meta", key: "m", data: []byte("{}"), size: 2, sha: strings.ToUpper(good)},
		{kind: "bundle", key: "b", data: []byte("bundle"), size: 6, sha: good},
	}, dest.Retention{}, progress); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(d.keys, ","); got != "m,b" {
		t.Errorf("stored %s, want m,b", got)
	}
	if got := progress.written(); len(got) != 2 || got[0].Key != "b" || got[0].SHA256 != good || got[1].Key != "m" {
		t.Errorf("recorded %+v", got)
	}
	if line, err := sha256sumLine(good, "r.bundle"); err != nil || string(line) != good+"  r.bundle\n" {
		t.Errorf("the checksum file would say %q, %v", line, err)
	}
}
