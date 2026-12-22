//go:build integration

package pipeline_test

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"gitdr.io/gitdr/internal/config"
	s3backend "gitdr.io/gitdr/internal/dest/s3"
	"gitdr.io/gitdr/internal/gitexec"
	"gitdr.io/gitdr/internal/pipeline"
)

// TestMinIOALostLFSObject runs four nights of one repository into a real Object Lock store: every
// LFS object is at the source, one is lost there, nothing changes, and the object is back. Each
// night's manifest is then verified, drilled and restored from the store.
func TestMinIOALostLFSObject(t *testing.T) {
	endpoint := s3Endpoint(t)
	region := envOr("AWS_REGION", "us-east-1")
	bucket := fmt.Sprintf("gitdr-itest-lfs-%d", time.Now().UnixNano()) // nothing in it can be deleted
	l := newLFSRun(t)
	t.Chdir(t.TempDir()) // the drills restore, and git must not find this repository around them
	ctx := context.Background()
	provisionLockedBucket(ctx, t, endpoint, region, bucket)
	dst, err := s3backend.New(ctx, s3backend.Options{Bucket: bucket, Region: region, Endpoint: endpoint, UsePathStyle: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	l.cfg.Destination.S3.Bucket = bucket
	// Long enough for the locks of nights in the past to end in the future, and for the third night
	// to rely on the second one's copy.
	l.cfg.Destination.Retention = config.RetentionConfig{Mode: "COMPLIANCE", Days: 9}

	last := time.Now().UTC().Truncate(time.Second)
	at := func(night int) time.Time { return last.AddDate(0, 0, night-4) }
	keys := map[int]string{}
	backup := func(night int, wantStatus string, wantMissing []lfsObject) []map[string]any {
		t.Helper()
		e, key, log, err := l.runInto(t, dst, at(night))
		if err != nil || e.Status != wantStatus || !slices.Equal(e.missing(), wantMissing) {
			t.Fatalf("night %d = %s %q %q, missing %+v (%v); want %s, missing %+v", night, e.Status, e.Reason, e.Error, e.missing(), err, wantStatus, wantMissing)
		}
		keys[night] = key
		return missingWarnings(t, log)
	}
	lost := []lfsObject{l.second}

	if w := backup(1, pipeline.StatusSuccess, nil); len(w) != 0 {
		t.Errorf("night 1 warned about %+v", w)
	}
	l.loses(t, l.second)
	l.pushes(t, "note.txt", "another commit")
	if w := backup(2, pipeline.StatusSuccess, lost); len(w) != 1 || w[0]["inCopyOf"] != at(1).Format(time.RFC3339) {
		t.Errorf("night 2 warnings = %+v, want one that names the copy of %s", w, at(1).Format(time.RFC3339))
	}
	if w := backup(3, pipeline.StatusSkipped, lost); len(w) != 1 || w[0]["inCopyOf"] != at(1).Format(time.RFC3339) {
		t.Errorf("night 3 warnings = %+v, want one that names the same copy", w)
	}
	l.gets(t, l.second)
	backup(4, pipeline.StatusSuccess, nil)

	for night, missing := range map[int]int{1: 0, 2: 1, 3: 1, 4: 0} {
		if res, err := pipeline.Verify(ctx, pipeline.VerifyDeps{Dest: dst, PublicKey: l.pub}, keys[night]); err != nil || (res.SourceLacked != "") != (missing > 0) {
			t.Errorf("verify of night %d: %v, %+v", night, err, res)
		}
		for _, pub := range []ed25519.PublicKey{l.pub, nil} {
			res, err := pipeline.Drill(ctx, pipeline.DrillDeps{Dest: dst, Git: gitexec.New(nil), PublicKey: pub, ToolVersion: "itest"},
				pipeline.DrillRequest{ManifestKey: keys[night], WorkDir: t.TempDir()})
			if err != nil || res.Report.Repos[0].LFSObjectsMissing != missing {
				t.Errorf("drill of night %d, public key %v: %v, %+v; want %d missing", night, pub != nil, err, res, missing)
			}
		}
	}

	// The first night's copy is the one with the object, as nights 2 and 3 say.
	for night, want := range map[int]string{1: "", 2: pointerTo(l.second)} {
		out := filepath.Join(t.TempDir(), "restored")
		if _, err := pipeline.Restore(ctx, pipeline.RestoreDeps{Dest: dst, Git: gitexec.New(nil), PublicKey: l.pub},
			pipeline.RestoreRequest{ManifestKey: keys[night], Owner: "octo", Name: "lfsrepo", OutDir: out}); err != nil {
			t.Fatalf("restore of night %d: %v", night, err)
		}
		b, err := os.ReadFile(filepath.Join(out, "second.bin"))
		if err != nil {
			t.Fatal(err)
		}
		if want == "" && objectOf(b) != l.second || want != "" && string(b) != want {
			t.Errorf("second.bin of night %d is %d bytes that are not what that copy has", night, len(b))
		}
	}
}
