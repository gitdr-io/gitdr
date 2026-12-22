package pipeline_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"gitdr.io/gitdr/internal/crypto"
	"gitdr.io/gitdr/internal/dest"
	"gitdr.io/gitdr/internal/gitexec"
	"gitdr.io/gitdr/internal/pipeline"
)

// Objects somebody put something over, in a bucket that keeps what was there.

// versionedDest is a memDest whose bucket keeps the versions of its objects, as one with an object
// lock does. What is put over an object, or a delete, lands on top, and a read of the key gets that.
type versionedDest struct {
	*memDest
	kept   map[string][]keptVersion // newest first, for the keys something was put over
	listed map[string]int64         // the size a listing gives for a key, when it is not the real one
	asked  []string                 // every request for versions, in order

	refuseVersions, refuseVersion error
}

type keptVersion struct {
	dest.Version
	body []byte
}

func keepVersions(md *memDest) *versionedDest {
	return &versionedDest{memDest: md, kept: map[string][]keptVersion{}, listed: map[string]int64{}}
}

// writeOver puts body on top of whatever is stored at key.
func (v *versionedDest) writeOver(key string, body []byte, at time.Time) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.push(key, keptVersion{dest.Version{Size: int64(len(body)), Written: at}, body})
	v.objs[key], v.modified[key] = body, at
}

// hide deletes the object at key, which leaves a marker on top of it.
func (v *versionedDest) hide(key string, at time.Time) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.push(key, keptVersion{dest.Version{Written: at, Hides: true}, nil})
	delete(v.objs, key)
}

func (v *versionedDest) push(key string, top keptVersion) {
	under := v.versionsOf(key)
	top.ID = "v" + strconv.Itoa(len(under)+1)
	v.kept[key] = append([]keptVersion{top}, under...)
}

func (v *versionedDest) versionsOf(key string) []keptVersion {
	if kept, ok := v.kept[key]; ok {
		return kept
	}
	body, ok := v.objs[key]
	if !ok {
		return nil
	}
	return []keptVersion{{dest.Version{ID: "v1", Size: int64(len(body)), Written: v.modified[key]}, body}}
}

func (v *versionedDest) List(ctx context.Context, prefix string) ([]dest.Object, error) {
	objs, err := v.memDest.List(ctx, prefix)
	for i, o := range objs {
		if size, ok := v.listed[o.Key]; ok {
			objs[i].Size = size
		}
	}
	return objs, err
}

func (v *versionedDest) Versions(ctx context.Context, key string) iter.Seq2[dest.Version, error] {
	return func(yield func(dest.Version, error) bool) {
		v.mu.Lock()
		v.asked = append(v.asked, "versions of "+key)
		versions, refused := slices.Clone(v.versionsOf(key)), v.refuseVersions
		v.mu.Unlock()
		if refused != nil {
			yield(dest.Version{}, refused)
			return
		}
		for _, k := range versions {
			if !yield(k.Version, nil) {
				return
			}
		}
	}
}

func (v *versionedDest) GetVersion(_ context.Context, key, id string) (io.ReadCloser, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.asked = append(v.asked, id+" of "+key)
	if v.refuseVersion != nil {
		return nil, v.refuseVersion
	}
	for _, k := range v.versionsOf(key) {
		if k.ID == id && !k.Hides {
			return io.NopCloser(bytes.NewReader(k.body)), nil
		}
	}
	return nil, fmt.Errorf("no version %s of %s", id, key)
}

var _ dest.VersionReader = (*versionedDest)(nil)

// writtenOverAt is when these tests put something over an object.
var writtenOverAt = time.Date(2026, 6, 20, 3, 4, 5, 0, time.UTC)

// overrun is a backup somebody wrote over, and the keys of what it stored.
type overrun struct {
	*restoreFixture
	store                                   *versionedDest
	bundle, sidecar, lfs, meta, manifest    string
	olderManifest, olderSignature, aPlanted []byte
}

// backedUp is one backup without LFS objects and one with, made the first time a test asks for it.
// What it stored is all in memory, so every test after that takes a copy of its own.
var backedUp = map[bool]*overrun{}

func backupToWriteOver(t *testing.T, lfs bool) *overrun {
	t.Helper()
	if lfs {
		requireLFS(t)
	}
	if backedUp[lfs] == nil {
		backedUp[lfs] = newOverrun(t, lfs)
	}
	o := *backedUp[lfs]
	f := *o.restoreFixture
	f.md = newMemDest(true)
	maps.Copy(f.md.objs, o.md.objs)
	maps.Copy(f.md.modified, o.md.modified)
	o.restoreFixture, o.store = &f, keepVersions(f.md)
	return &o
}

func newOverrun(t *testing.T, lfs bool) *overrun {
	t.Helper()
	f := backupForRestore(t, lfs)
	base := "github.com/octo/" + f.name + "/2026-06-13/" + f.name
	o := &overrun{
		restoreFixture: f, manifest: f.res.ManifestKey,
		bundle: base + ".bundle", sidecar: base + ".sha256", lfs: base + ".lfs.tar", meta: base + ".meta.json",
		aPlanted: []byte("not what gitdr stored"),
	}
	// An older run's manifest with its signature: both real, and of the copy it made the day before.
	signer, err := crypto.ParsePrivateKey(f.privPEM)
	if err != nil {
		t.Fatal(err)
	}
	older := *f.res.Manifest
	older.FinishedAt = older.FinishedAt.AddDate(0, 0, -1)
	older.Repos = slices.Clone(older.Repos)
	artifacts := slices.Clone(older.Repos[0].Artifacts)
	for i := range artifacts {
		artifacts[i].Key = strings.Replace(artifacts[i].Key, "2026-06-13", "2026-06-12", 1)
	}
	older.Repos[0].Artifacts = artifacts
	if o.olderManifest, err = older.Canonical(); err != nil {
		t.Fatal(err)
	}
	o.olderSignature = signed(signer, o.olderManifest)
	return o
}

func signed(signer ed25519.PrivateKey, doc []byte) []byte {
	return []byte(base64.StdEncoding.EncodeToString(crypto.Sign(signer, doc)))
}

// over puts body on top of the object at key.
func (o *overrun) over(key string, body []byte) { o.store.writeOver(key, body, writtenOverAt) }

// lose makes what is stored at key something else of the same size, with no trace of what gitdr stored
// there, as in a store with no lock. It returns what is there then.
func (o *overrun) lose(key string) []byte {
	o.md.objs[key] = o.flipped(key)
	return o.md.objs[key]
}

// flipped is what is stored at key with one byte of it changed.
func (o *overrun) flipped(key string) []byte {
	b := bytes.Clone(o.md.objs[key])
	b[len(b)/2] ^= 1
	return b
}

// wayOver is one way to write over a backup. read is the keys of what a restore or a drill reads that
// was written over, and unread of what only verify reads.
type wayOver struct {
	name    string
	lfs     bool
	write   func(o *overrun)
	read    func(o *overrun) []string
	unread  func(o *overrun) []string
	deleted bool // by a delete, and not by other content
	byKey   bool // a listing no longer shows the manifest, so only its key finds it
}

func waysOver() []wayOver {
	bundle := func(o *overrun) []string { return []string{o.bundle} }
	lfs := func(o *overrun) []string { return []string{o.lfs} }
	manifest := func(o *overrun) []string { return []string{o.manifest} }
	signature := func(o *overrun) []string { return []string{o.manifest + ".sig"} }
	pair := func(o *overrun) []string { return []string{o.manifest, o.manifest + ".sig"} }
	return []wayOver{
		{name: "the bundle, with other content", read: bundle, write: func(o *overrun) { o.over(o.bundle, o.aPlanted) }},
		{name: "the bundle, with as many bytes", read: bundle, write: func(o *overrun) { o.over(o.bundle, o.flipped(o.bundle)) }},
		{name: "the bundle, with more bytes", read: bundle, write: func(o *overrun) {
			o.over(o.bundle, append(bytes.Clone(o.md.objs[o.bundle]), 0))
		}},
		{name: "the bundle, three times", read: bundle, write: func(o *overrun) {
			for range 3 {
				o.over(o.bundle, o.flipped(o.bundle))
				o.over(o.bundle, o.aPlanted)
			}
		}},
		{name: "the bundle, deleted", read: bundle, deleted: true, write: func(o *overrun) { o.store.hide(o.bundle, writtenOverAt) }},
		{name: "the bundle and its checksum, with a pair that agrees", read: bundle, write: func(o *overrun) {
			o.over(o.bundle, o.aPlanted)
			o.over(o.sidecar, []byte(crypto.SHA256Bytes(o.aPlanted)+"  "+o.name+".bundle\n"))
		}, unread: func(o *overrun) []string { return []string{o.sidecar} }},
		{name: "the checksum alone", write: func(o *overrun) { o.over(o.sidecar, o.aPlanted) },
			unread: func(o *overrun) []string { return []string{o.sidecar} }},
		{name: "the metadata, deleted", deleted: true, write: func(o *overrun) { o.store.hide(o.meta, writtenOverAt) },
			unread: func(o *overrun) []string { return []string{o.meta} }},
		{name: "the LFS archive, with other content", lfs: true, read: lfs, write: func(o *overrun) { o.over(o.lfs, o.aPlanted) }},
		{name: "the LFS archive, with as many bytes", lfs: true, read: lfs, write: func(o *overrun) { o.over(o.lfs, o.flipped(o.lfs)) }},
		{name: "the LFS archive, deleted", lfs: true, read: lfs, deleted: true, write: func(o *overrun) { o.store.hide(o.lfs, writtenOverAt) }},
		{name: "the manifest, with other content", read: manifest, write: func(o *overrun) { o.over(o.manifest, o.aPlanted) }},
		{name: "the manifest, with one a listing says is too large", read: manifest, write: func(o *overrun) {
			o.over(o.manifest, o.aPlanted)
			o.store.listed[o.manifest] = 200 << 20
		}},
		{name: "the manifest and its signature, with an older run's", read: pair, write: func(o *overrun) {
			o.over(o.manifest, o.olderManifest)
			o.over(o.manifest+".sig", o.olderSignature)
		}},
		{name: "the signature, with other content", read: signature, write: func(o *overrun) { o.over(o.manifest+".sig", o.aPlanted) }},
		{name: "the signature, with more bytes than one has", read: signature, write: func(o *overrun) {
			o.over(o.manifest+".sig", bytes.Repeat([]byte("A"), 1<<17))
		}},
		{name: "the signature, deleted", read: signature, deleted: true, write: func(o *overrun) { o.store.hide(o.manifest+".sig", writtenOverAt) }},
		{name: "the manifest and its signature, deleted", read: pair, deleted: true, byKey: true, write: func(o *overrun) {
			o.store.hide(o.manifest, writtenOverAt)
			o.store.hide(o.manifest+".sig", writtenOverAt)
		}},
	}
}

// eachWayOver writes over a backup in every way and hands it to check.
func eachWayOver(t *testing.T, check func(t *testing.T, o *overrun, way wayOver)) {
	t.Helper()
	t.Chdir(t.TempDir())
	for _, way := range waysOver() {
		t.Run(way.name, func(t *testing.T) {
			o := backupToWriteOver(t, way.lfs)
			way.write(o)
			check(t, o, way)
		})
	}
}

// underneath is what a command has to say was written over: these keys, sorted, with the version gitdr
// stored, which here is always the first, and when it was written over.
func underneath(keys []string, deleted bool) []pipeline.WrittenOver {
	keys = slices.Sorted(slices.Values(keys))
	var want []pipeline.WrittenOver
	for _, k := range keys {
		want = append(want, pipeline.WrittenOver{Key: k, VersionID: "v1", At: writtenOverAt, Deleted: deleted})
	}
	return want
}

func keysFrom(of func(*overrun) []string, o *overrun) []string {
	if of == nil {
		return nil
	}
	return of(o)
}

// A restore reads the version the signed manifest records from underneath what was put on top of it,
// says so, and restores the same repository.
func TestACopyWrittenOverIsStillRestored(t *testing.T) {
	eachWayOver(t, func(t *testing.T, o *overrun, way wayOver) {
		want := underneath(keysFrom(way.read, o), way.deleted)
		for name, req := range map[string]pipeline.RestoreRequest{
			"by its manifest": {ManifestKey: o.manifest, Owner: "octo", Name: o.name},
			"by its date":     {Host: "github.com", Owner: "octo", Name: o.name, Date: "2026-06-13"},
		} {
			req.OutDir = filepath.Join(t.TempDir(), "restored")
			var logs bytes.Buffer
			res, err := pipeline.Restore(context.Background(), pipeline.RestoreDeps{
				Dest: o.store, Git: gitexec.New(nil), PublicKey: o.pub, Logger: slog.New(slog.NewJSONHandler(&logs, nil)),
			}, req)
			if name == "by its date" && way.byKey {
				if err == nil || !strings.Contains(err.Error(), "no signed manifest records") {
					t.Errorf("%s: %v, want it not found: no listing shows the manifest", name, err)
				}
				continue
			}
			if err != nil {
				t.Errorf("%s: %v", name, err)
				continue
			}
			if !slices.Equal(res.WrittenOver, want) {
				t.Errorf("%s: writtenOver = %+v, want %+v", name, res.WrittenOver, want)
			}
			if !strings.Contains(res.Verification, "verified against the signed manifest") {
				t.Errorf("%s: %q does not say it was held to the signed manifest", name, res.Verification)
			}
			if b, err := os.ReadFile(filepath.Join(req.OutDir, "README.md")); !way.lfs && (err != nil || string(b) != "hello gitdr\n") {
				t.Errorf("%s: README.md = %q, %v", name, b, err)
			}
			if got := strings.Count(logs.String(), `"level":"WARN"`); got < len(want) {
				t.Errorf("%s: %d warnings in the log for %d objects written over:\n%s", name, got, len(want), logs.String())
			}
		}
	})
}

// A drill proves what a restore gives, so it passes too, and its signed report says what it read from
// underneath.
func TestADrillOfACopyWrittenOverPassesAndSaysSo(t *testing.T) {
	eachWayOver(t, func(t *testing.T, o *overrun, way wayOver) {
		want := underneath(keysFrom(way.read, o), way.deleted)
		signer, err := crypto.ParsePrivateKey(o.privPEM)
		if err != nil {
			t.Fatal(err)
		}
		reqs := map[string]pipeline.DrillRequest{"by its manifest": {ManifestKey: o.manifest}}
		if !way.byKey {
			reqs["the newest"] = pipeline.DrillRequest{Host: "github.com", Owner: "octo"}
		}
		hour := 13
		for name, req := range reqs {
			hour++
			req.WorkDir = t.TempDir()
			res, err := pipeline.Drill(context.Background(), pipeline.DrillDeps{
				Dest: o.store, Git: gitexec.New(nil), PublicKey: o.pub, SigningKey: signer, ToolVersion: "test",
				Now: func() time.Time { return time.Date(2026, 6, 21, hour, 0, 0, 0, time.UTC) },
			}, req)
			if err != nil || res.Report.Status != pipeline.StatusSuccess {
				t.Errorf("%s: %v, %+v", name, err, res)
				continue
			}
			if !slices.Equal(res.Report.WrittenOver, want) {
				t.Errorf("%s: writtenOver = %+v, want %+v", name, res.Report.WrittenOver, want)
			}
			// The stored report is the evidence, so it has to be in there.
			var stored struct{ WrittenOver []pipeline.WrittenOver }
			if err := json.Unmarshal(o.md.objs[res.ReportKey], &stored); err != nil || !slices.Equal(stored.WrittenOver, want) {
				t.Errorf("%s: the stored report has %+v (%v), want %+v", name, stored.WrittenOver, err, want)
			}
		}
	})
}

// Somebody did it, so a verify fails, as it does for anything else that was tampered with. What it says
// is that gitdr's copy is still there, and where.
func TestVerifyFindsACopyWrittenOver(t *testing.T) {
	eachWayOver(t, func(t *testing.T, o *overrun, way wayOver) {
		read, unread := keysFrom(way.read, o), keysFrom(way.unread, o)
		want := underneath(slices.Concat(read, unread), way.deleted)
		res, err := pipeline.Verify(context.Background(), pipeline.VerifyDeps{Dest: o.store, PublicKey: o.pub, Concurrency: 4}, o.manifest)
		if err == nil {
			t.Error("verify passed")
		}
		if !slices.Equal(res.WrittenOver, want) {
			t.Errorf("writtenOver = %+v, want %+v", res.WrittenOver, want)
		}
		var says []string
		for _, w := range want {
			how := "written over at 2026-06-20T03:04:05Z"
			if way.deleted {
				how = "deleted at 2026-06-20T03:04:05Z, which put a marker on top of it"
			}
			says = append(says, w.Key+": "+how+`. What gitdr stored is still there, as version "v1"`)
		}
		got := slices.Sorted(slices.Values(res.Failures))
		if slices.Sort(says); !slices.Equal(got, says) {
			t.Errorf("failures:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(says, "\n"))
		}
		// An artifact that was written over is not counted as one that is right, and one that was not
		// still is, whatever happened to the manifest.
		artifacts := len(o.res.Manifest.Repos[0].Artifacts)
		wrong := 0
		for _, k := range slices.Concat(read, unread) {
			if !strings.HasPrefix(k, o.manifest) {
				wrong++
			}
		}
		if res.ArtifactsChecked != artifacts || res.ArtifactsOK != artifacts-wrong {
			t.Errorf("artifacts %d/%d ok, want %d/%d", res.ArtifactsOK, res.ArtifactsChecked, artifacts-wrong, artifacts)
		}
		// signatureValid stays what it was: whether the signature holds over what is under the key now.
		if now := signatureHolds(o); res.SignatureValid != now {
			t.Errorf("signatureValid = %v, want %v", res.SignatureValid, now)
		}
	})
}

// signatureHolds is ed25519's own word on what is stored now under the manifest's key and its
// signature's.
func signatureHolds(o *overrun) bool {
	sig, err := base64.StdEncoding.DecodeString(string(o.md.objs[o.manifest+".sig"]))
	return err == nil && len(sig) == ed25519.SignatureSize && ed25519.Verify(o.pub, o.md.objs[o.manifest], sig)
}

// With nothing good underneath, every command fails as it did, and says that it looked.
func TestACopyWithNothingGoodUnderneathStillFails(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		write func(o *overrun)
		// What restore says first, and what verify says and restore ends with.
		restore, verify string
	}{
		{
			name:    "the bundle",
			write:   func(o *overrun) { o.lose(o.bundle); o.over(o.bundle, o.aPlanted) },
			restore: "checksum mismatch: bundle github.com/octo/hello/2026-06-13/hello.bundle does not match the signed manifest",
			verify:  ".bundle: checksum mismatch; what gitdr stored is not among the older versions of it (1)",
		},
		{
			name: "the bundle, with more versions than are read",
			write: func(o *overrun) {
				lost := o.lose(o.bundle)
				for range 30 {
					o.over(o.bundle, lost)
				}
			},
			restore: "does not match the signed manifest",
			verify:  ".bundle: checksum mismatch; what gitdr stored is not among the oldest 20 of the 30 older versions of it",
		},
		{
			name: "the bundle, with as many versions as are read",
			write: func(o *overrun) {
				lost := o.lose(o.bundle)
				for range 20 {
					o.over(o.bundle, lost)
				}
			},
			restore: "does not match the signed manifest",
			verify:  ".bundle: checksum mismatch; what gitdr stored is not among the older versions of it (20)",
		},
		{
			name: "the bundle, deleted",
			write: func(o *overrun) {
				o.lose(o.bundle)
				o.over(o.bundle, o.aPlanted)
				o.store.hide(o.bundle, writtenOverAt)
			},
			restore: "not found",
			verify:  "; what gitdr stored is not among the older versions of it (2)",
		},
		{
			name:    "the manifest",
			write:   func(o *overrun) { o.lose(o.manifest); o.over(o.manifest, o.aPlanted) },
			restore: "does not match its signature",
			verify:  "; what gitdr stored is not among the older versions of it and its signature (1)",
		},
		{
			name: "the manifest, deleted and written again",
			write: func(o *overrun) {
				o.lose(o.manifest)
				o.store.hide(o.manifest, writtenOverAt)
				o.over(o.manifest, o.aPlanted)
			},
			restore: "does not match its signature",
			verify:  "; what gitdr stored is not among the older versions of it and its signature (1)",
		},
		{
			name: "the manifest and its signature",
			write: func(o *overrun) {
				o.lose(o.manifest)
				o.over(o.manifest, o.aPlanted)
				o.over(o.manifest+".sig", o.aPlanted)
			},
			restore: "does not match its signature",
			verify:  "; what gitdr stored is not among the older versions of it and its signature (2)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := backupToWriteOver(t, false)
			tc.write(o)
			_, err := pipeline.Restore(ctx, pipeline.RestoreDeps{Dest: o.store, Git: gitexec.New(nil), PublicKey: o.pub},
				pipeline.RestoreRequest{ManifestKey: o.manifest, Owner: "octo", Name: o.name, OutDir: filepath.Join(t.TempDir(), "restored")})
			_, looked, _ := strings.Cut(tc.verify, "; ")
			if err == nil || !strings.Contains(err.Error(), tc.restore) || !strings.HasSuffix(err.Error(), "; "+looked) {
				t.Errorf("restore: %v, want it to say %q and to end in %q", err, tc.restore, looked)
			}
			res, err := pipeline.Verify(ctx, pipeline.VerifyDeps{Dest: o.store, PublicKey: o.pub}, o.manifest)
			if err == nil || len(res.WrittenOver) != 0 {
				t.Errorf("verify: %v, writtenOver %+v, want it to fail and to name no version", err, res.WrittenOver)
			}
			if said := err.Error() + "\n" + strings.Join(res.Failures, "\n"); !strings.Contains(said, tc.verify) {
				t.Errorf("verify said:\n%s\nwant %q", said, tc.verify)
			}
		})
	}
}

// Without the permission to look underneath, the failure is the one it was, with what the store would
// not do and, in the store's own error, what that takes.
func TestARefusedLookUnderneathIsSaid(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	refused := errors.New("the store refused, and this takes s3:SomePermission")
	for _, tc := range []struct {
		name   string
		refuse func(o *overrun)
		want   string
	}{
		{"to list the versions", func(o *overrun) { o.store.refuseVersions = refused }, "older versions of it could not be looked for: "},
		{"to read one", func(o *overrun) { o.store.refuseVersion = refused }, "an older version of it could not be read: "},
	} {
		for _, key := range []string{"bundle", "manifest", "signature"} {
			t.Run(tc.name+" of the "+key, func(t *testing.T) {
				o := backupToWriteOver(t, false)
				o.over(map[string]string{"bundle": o.bundle, "manifest": o.manifest, "signature": o.manifest + ".sig"}[key], o.aPlanted)
				tc.refuse(o)
				_, err := pipeline.Restore(ctx, pipeline.RestoreDeps{Dest: o.store, Git: gitexec.New(nil), PublicKey: o.pub},
					pipeline.RestoreRequest{ManifestKey: o.manifest, Owner: "octo", Name: o.name, OutDir: filepath.Join(t.TempDir(), "restored")})
				if err == nil || !strings.Contains(err.Error(), "does not match") || !strings.Contains(err.Error(), tc.want+refused.Error()) || !errors.Is(err, refused) {
					t.Errorf("restore: %v, want what was wrong with it, then %q", err, tc.want+refused.Error())
				}
				res, err := pipeline.Verify(ctx, pipeline.VerifyDeps{Dest: o.store, PublicKey: o.pub}, o.manifest)
				if err == nil {
					t.Fatal("verify passed")
				}
				if said := err.Error() + "\n" + strings.Join(res.Failures, "\n"); !strings.Contains(said, tc.want+refused.Error()) {
					t.Errorf("verify said:\n%s\nwant %q", said, tc.want+refused.Error())
				}
			})
		}
	}
}

// A run that skips a repository relies on a copy an earlier run made, and the drill finds that run's
// manifest in a listing. What was put over it, or over its signature, does not hide the copy.
func TestADrillFindsAnEarlierCopyWhoseManifestWasWrittenOver(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	pub, signer := drillKeys(t)
	for name, write := range map[string]func(v *versionedDest, manifest string){
		"the manifest": func(v *versionedDest, manifest string) { v.writeOver(manifest, []byte("nothing"), writtenOverAt) },
		"the manifest, with one a listing says is too large": func(v *versionedDest, manifest string) {
			v.writeOver(manifest, []byte("nothing"), writtenOverAt)
			v.listed[manifest] = 200 << 20
		},
		"the signature, deleted": func(v *versionedDest, manifest string) { v.hide(manifest+".sig", writtenOverAt) },
	} {
		t.Run(name, func(t *testing.T) {
			md := newMemDest(true)
			repos := slugRepos("github.com", initFixtureRepo(t), "octo/hello")
			var runs []*pipeline.BackupResult
			for n := 1; n <= 2; n++ {
				res, _, err := runLogged(md, recopyConfig(), signer, night(n), repos)
				if err != nil {
					t.Fatal(err)
				}
				runs = append(runs, res)
			}
			if e := runs[1].Manifest.Repos[0]; e.Status != pipeline.StatusSkipped {
				t.Fatalf("the second night is %s, want it to rely on the first", e.Status)
			}
			v := keepVersions(md)
			write(v, runs[0].ManifestKey)
			res, err := pipeline.Drill(ctx, pipeline.DrillDeps{Dest: v, Git: gitexec.New(nil), PublicKey: pub, ToolVersion: "test"},
				pipeline.DrillRequest{ManifestKey: runs[1].ManifestKey, WorkDir: t.TempDir()})
			if err != nil {
				t.Fatalf("drill: %v, %+v", err, res)
			}
			if r := res.Report.Repos[0]; r.CopyManifestKey != runs[0].ManifestKey || len(res.Report.WrittenOver) != 1 {
				t.Errorf("drilled the copy of %q, writtenOver %+v, want the first night's, and one object written over", r.CopyManifestKey, res.Report.WrittenOver)
			}
		})
	}
}

// The oldest version is the one gitdr stored, since it writes only where nothing is stored, so however
// many were put on top of it, it takes one read.
func TestTheVersionGitdrStoredIsReadFirst(t *testing.T) {
	t.Chdir(t.TempDir())
	o := backupToWriteOver(t, false)
	planted := o.flipped(o.bundle)
	for range 500 {
		o.over(o.bundle, planted)
	}
	res, err := pipeline.Restore(context.Background(), pipeline.RestoreDeps{Dest: o.store, Git: gitexec.New(nil), PublicKey: o.pub},
		pipeline.RestoreRequest{ManifestKey: o.manifest, Owner: "octo", Name: o.name, OutDir: filepath.Join(t.TempDir(), "restored")})
	if err != nil || len(res.WrittenOver) != 1 || res.WrittenOver[0].VersionID != "v1" {
		t.Fatalf("restore: %v, %+v", err, res)
	}
	if want := []string{"versions of " + o.bundle, "v1 of " + o.bundle}; !slices.Equal(o.store.asked, want) {
		t.Errorf("asked for %v, want %v", o.store.asked, want)
	}
}

// gitdr writes where nothing shows, and a delete marker shows nothing. So whoever writes to the bucket
// can have left versions under a key before gitdr wrote it, more of them than are ever read. They are
// passed over by their size, which nobody knows before the copy is made.
func TestWhatWasThereBeforeGitdrIsPassedOver(t *testing.T) {
	t.Chdir(t.TempDir())
	o := backupToWriteOver(t, false)
	stored, at := o.md.objs[o.bundle], o.md.modified[o.bundle]
	versions := []keptVersion{
		{dest.Version{ID: "gitdr's", Size: int64(len(stored)), Written: at}, stored},
		{dest.Version{ID: "a delete", Written: at.Add(-time.Minute), Hides: true}, nil},
	}
	for range 30 {
		versions = append(versions, keptVersion{dest.Version{ID: "before", Size: int64(len(o.aPlanted)), Written: at.Add(-time.Hour)}, o.aPlanted})
	}
	o.store.kept[o.bundle] = versions
	o.over(o.bundle, o.aPlanted)
	res, err := pipeline.Restore(context.Background(), pipeline.RestoreDeps{Dest: o.store, Git: gitexec.New(nil), PublicKey: o.pub},
		pipeline.RestoreRequest{ManifestKey: o.manifest, Owner: "octo", Name: o.name, OutDir: filepath.Join(t.TempDir(), "restored")})
	if err != nil || len(res.WrittenOver) != 1 || res.WrittenOver[0].VersionID != "gitdr's" {
		t.Fatalf("restore: %v, %+v", err, res)
	}
	if want := []string{"versions of " + o.bundle, "gitdr's of " + o.bundle}; !slices.Equal(o.store.asked, want) {
		t.Errorf("asked for %v, want %v", o.store.asked, want)
	}
}

// What was put over a bundle can be of any size. A restore stops reading it at the size the manifest
// records, and never puts more than that on the scratch disk.
func TestAHugeObjectOnTopIsNotReadWhole(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, lfs := range []bool{false, true} {
		o := backupToWriteOver(t, lfs)
		key := o.bundle
		if lfs {
			key = o.lfs
		}
		o.over(key, o.aPlanted)
		size := int64(len(o.store.versionsOf(key)[1].body))
		var read counted
		store := &hugeOnTop{versionedDest: o.store, key: key, read: &read}
		res, err := pipeline.Restore(context.Background(), pipeline.RestoreDeps{Dest: store, Git: gitexec.New(nil), PublicKey: o.pub},
			pipeline.RestoreRequest{ManifestKey: o.manifest, Owner: "octo", Name: o.name, OutDir: filepath.Join(t.TempDir(), "restored")})
		if err != nil || len(res.WrittenOver) != 1 {
			t.Fatalf("restore: %v, %+v", err, res)
		}
		if read.n > size+64<<10 {
			t.Errorf("read %d bytes of what was put over an object of %d", read.n, size)
		}
		vres, err := pipeline.Verify(context.Background(), pipeline.VerifyDeps{Dest: store, PublicKey: o.pub}, o.manifest)
		if err == nil || len(vres.WrittenOver) != 1 {
			t.Fatalf("verify: %v, %+v", err, vres)
		}
		if read.n > 2*(size+64<<10) {
			t.Errorf("verify read %d bytes of what was put over an object of %d", read.n, size)
		}
	}
}

// hugeOnTop answers a read of key with 64 MiB. That is not huge, so that an engine that reads all of it
// fails the test and does not fill the disk of whoever runs it.
type hugeOnTop struct {
	*versionedDest
	key  string
	read *counted
}

type counted struct{ n int64 }

func (c *counted) Write(p []byte) (int, error) { c.n += int64(len(p)); return len(p), nil }

func (h *hugeOnTop) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if key == h.key {
		return io.NopCloser(io.TeeReader(&generated{size: 64 << 20}, h.read)), nil
	}
	return h.versionedDest.Get(ctx, key)
}

// A copy nobody touched costs no request more than it did, and neither does one nothing can vouch for.
func TestVersionsAreAskedForOnlyWhenTheyCanHelp(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	restore := func(o *overrun, pub ed25519.PublicKey) error {
		_, err := pipeline.Restore(ctx, pipeline.RestoreDeps{Dest: o.store, Git: gitexec.New(nil), PublicKey: pub},
			pipeline.RestoreRequest{Host: "github.com", Owner: "octo", Name: o.name, Date: "2026-06-13", OutDir: filepath.Join(t.TempDir(), "restored")})
		return err
	}
	drill := func(o *overrun, pub ed25519.PublicKey) error {
		_, err := pipeline.Drill(ctx, pipeline.DrillDeps{Dest: o.store, Git: gitexec.New(nil), PublicKey: pub, ToolVersion: "test"},
			pipeline.DrillRequest{ManifestKey: o.manifest, WorkDir: t.TempDir()})
		return err
	}
	t.Run("a copy as gitdr stored it", func(t *testing.T) {
		o := backupToWriteOver(t, false)
		if err := restore(o, o.pub); err != nil {
			t.Error("restore:", err)
		}
		if err := drill(o, o.pub); err != nil {
			t.Error("drill:", err)
		}
		if _, err := pipeline.Verify(ctx, pipeline.VerifyDeps{Dest: o.store, PublicKey: o.pub}, o.manifest); err != nil {
			t.Error("verify:", err)
		}
		if len(o.store.asked) != 0 {
			t.Errorf("asked for %v", o.store.asked)
		}
	})
	t.Run("no public key", func(t *testing.T) {
		o := backupToWriteOver(t, false)
		o.over(o.bundle, o.aPlanted)
		if err := restore(o, nil); err == nil || !strings.Contains(err.Error(), "checksum mismatch") || !strings.Contains(err.Error(), "manifest.publicKeyPath") {
			t.Errorf("restore: %v, want the mismatch, and what would let it look underneath", err)
		}
		if err := drill(o, nil); !errors.Is(err, pipeline.ErrDrillFailures) {
			t.Errorf("drill: %v, want it failed", err)
		}
		o.over(o.manifest, o.aPlanted)
		if err := drill(o, nil); err == nil {
			t.Error("a drill of a manifest that was written over passed without the key")
		}
		if len(o.store.asked) != 0 {
			t.Errorf("asked for %v: nothing says which version is the good one", o.store.asked)
		}
	})
	t.Run("a verify that was stopped", func(t *testing.T) {
		o := backupToWriteOver(t, false)
		stopped, stop := context.WithCancel(ctx)
		defer stop()
		store := &stoppedAfterTheManifest{versionedDest: o.store, manifest: o.manifest, stop: stop}
		res, err := pipeline.Verify(stopped, pipeline.VerifyDeps{Dest: store, PublicKey: o.pub}, o.manifest)
		if err == nil || res.ArtifactsOK != 0 {
			t.Errorf("verify: %v, %+v", err, res)
		}
		for i, a := range o.res.Manifest.Repos[0].Artifacts {
			if res.Failures[i] != a.Key+": context canceled" {
				t.Errorf("failure %d = %q, want only that it was stopped", i, res.Failures[i])
			}
		}
		if len(o.store.asked) != 0 {
			t.Errorf("asked for %v", o.store.asked)
		}
	})
}

type stoppedAfterTheManifest struct {
	*versionedDest
	manifest string
	stop     func()
}

func (s *stoppedAfterTheManifest) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if !strings.HasPrefix(key, s.manifest) {
		s.stop()
		return nil, ctx.Err()
	}
	return s.versionedDest.Get(ctx, key)
}

// A backup never looks underneath. A previous manifest it cannot rely on costs it a full copy, and its
// credential needs no permission for it.
func TestABackupDoesNotLookUnderneath(t *testing.T) {
	t.Chdir(t.TempDir())
	_, signer := drillKeys(t)
	store := keepVersions(newMemDest(true))
	repos := slugRepos("github.com", initFixtureRepo(t), "octo/hello")
	backup := func(at time.Time) *pipeline.BackupResult {
		t.Helper()
		store.storeAt(at)
		res, err := pipeline.Backup(context.Background(), pipeline.BackupDeps{
			Config: recopyConfig(), Source: &fixtureSource{repos: repos}, Dest: store, Git: gitexec.New(nil),
			SigningKey: signer, ToolVersion: "test", Now: func() time.Time { return at },
		})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	first := backup(night(1))
	if e := backup(night(2)).Manifest.Repos[0]; e.Status != pipeline.StatusSkipped {
		t.Fatalf("the second night is %s, want it skipped as unchanged, or this shows nothing", e.Status)
	}
	for key := range store.objs {
		if strings.HasSuffix(key, ".manifest.json") {
			store.writeOver(key, []byte("not a manifest"), night(2))
		}
	}
	if e := backup(night(3)).Manifest.Repos[0]; e.Status != pipeline.StatusSuccess {
		t.Errorf("after the manifests were written over it is %s %s, want a full copy", e.Status, e.Reason)
	}
	if len(store.asked) != 0 || first.ManifestKey == "" {
		t.Errorf("asked for %v", store.asked)
	}
}

// A manifest is held to its name by verify too. An older run's manifest and signature put over a newer
// one's both verify, and what they record is another night.
func TestVerifyRefusesAManifestThatIsNotTheOneItsNameSays(t *testing.T) {
	t.Chdir(t.TempDir())
	o := backupToWriteOver(t, false)
	good, goodSignature := o.md.objs[o.manifest], o.md.objs[o.manifest+".sig"]
	o.md.objs[o.manifest], o.md.objs[o.manifest+".sig"] = o.olderManifest, o.olderSignature
	// A store that keeps no versions, so there is nothing to find underneath.
	res, err := pipeline.Verify(context.Background(), pipeline.VerifyDeps{Dest: o.md, PublicKey: o.pub}, o.manifest)
	if err == nil || !strings.Contains(err.Error(), "it is not the manifest its name says") {
		t.Errorf("verify: %v (%+v), want it refused by its name", err, res)
	}
	// Its signature holds, so a consumer that reads only the JSON finds the reason there.
	if !res.SignatureValid || len(res.Failures) != 1 || res.Failures[0] != err.Error() {
		t.Errorf("signatureValid %v, failures %q, want %q", res.SignatureValid, res.Failures, err)
	}
	// One stored under a name of somebody's own is still read. gitdr has never named one that way.
	o.md.objs["copy.json"], o.md.objs["copy.json.sig"] = good, goodSignature
	if _, err := pipeline.Verify(context.Background(), pipeline.VerifyDeps{Dest: o.md, PublicKey: o.pub}, "copy.json"); err != nil {
		t.Errorf("verify of a manifest under another name: %v", err)
	}
}

// A read that failed for a moment is a failure, as it was. Here what gitdr stored is on top, over
// something that was there before it and deleted, so nothing underneath is it. Taking the newest after
// all, on a second read, would end in a verify that exits 0 and says the signature is not valid.
func TestAReadThatFailedOnceIsNotTriedAgain(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	for _, key := range []string{"the manifest", "the signature", "the bundle"} {
		t.Run(key, func(t *testing.T) {
			o := backupToWriteOver(t, false)
			at := map[string]string{"the manifest": o.manifest, "the signature": o.manifest + ".sig", "the bundle": o.bundle}[key]
			before := o.flipped(at)
			o.store.kept[at] = []keptVersion{
				{dest.Version{ID: "v3", Size: int64(len(before)), Written: o.md.modified[at]}, o.md.objs[at]},
				{dest.Version{ID: "v2", Written: o.md.modified[at].Add(-time.Hour), Hides: true}, nil},
				{dest.Version{ID: "v1", Size: int64(len(before)), Written: o.md.modified[at].Add(-2 * time.Hour)}, before},
			}
			store := &failsOnce{versionedDest: o.store, key: at}
			res, err := pipeline.Verify(ctx, pipeline.VerifyDeps{Dest: store, PublicKey: o.pub}, o.manifest)
			if err == nil {
				t.Errorf("verify passed, with signatureValid %v", res.SignatureValid)
			}
			if said := fmt.Sprint(err, res.Failures); !strings.Contains(said, "connection reset") || len(res.WrittenOver) != 0 {
				t.Errorf("verify said %q, writtenOver %+v, want only that the read failed", said, res.WrittenOver)
			}
		})
	}
}

// failsOnce fails the first read of key, as a connection that broke does.
type failsOnce struct {
	*versionedDest
	key    string
	failed bool
}

func (f *failsOnce) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if key == f.key && !f.failed {
		f.failed = true
		return nil, errors.New("connection reset")
	}
	return f.versionedDest.Get(ctx, key)
}

// A drill report is a signed document as the manifest is.
func TestVerifyFindsADrillReportWrittenOver(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	signer := testSigner(t)
	pub := signer.Public().(ed25519.PublicKey)
	const key = "github.com/octo/drills/20260613T130000Z.drill.json"
	report := pipeline.DrillReport{
		Schema: pipeline.DrillSchema, DrillID: "20260613T130000Z-000000000000", ManifestKey: verifyKey, ManifestSigned: true,
		FinishedAt: time.Date(2026, 6, 13, 13, 0, 0, 0, time.UTC), Status: pipeline.StatusFailed, Eligible: 1, Drilled: 1,
		Repos: []pipeline.DrillRepo{{Slug: "octo/hello", Status: pipeline.StatusFailed, Error: "it did not come back"}},
	}
	doc := func(r pipeline.DrillReport) []byte {
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	older := report
	older.FinishedAt, older.Status, older.Repos = report.FinishedAt.AddDate(0, 0, -1), pipeline.StatusSuccess, nil

	for _, tc := range []struct {
		name  string
		write func(v *versionedDest)
		want  []string
	}{
		{"with other content", func(v *versionedDest) { v.writeOver(key, []byte("nothing to see"), writtenOverAt) }, []string{key}},
		{"with a better one of another day", func(v *versionedDest) {
			v.writeOver(key, doc(older), writtenOverAt)
			v.writeOver(key+".sig", signed(signer, doc(older)), writtenOverAt)
		}, []string{key, key + ".sig"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := keepVersions(newMemDest(true))
			v.objs[key], v.objs[key+".sig"] = doc(report), signed(signer, doc(report))
			tc.write(v)
			res, err := pipeline.VerifyDrill(ctx, pipeline.VerifyDeps{Dest: v, PublicKey: pub}, key)
			if err == nil || !strings.Contains(err.Error(), "What gitdr stored is still there, as version") {
				t.Errorf("err = %v, want it to say the report was written over and which version is the one", err)
			}
			if want := underneath(tc.want, false); !slices.Equal(res.WrittenOver, want) {
				t.Errorf("writtenOver = %+v, want %+v", res.WrittenOver, want)
			}
			// What it says is what the report gitdr stored says. The signature of another day's holds too.
			if res.SignatureValid != (len(tc.want) == 2) || res.Status != pipeline.StatusFailed || len(res.Failures) != 1 {
				t.Errorf("signatureValid %v, status %s, failures %v", res.SignatureValid, res.Status, res.Failures)
			}
		})
	}
}

// Two objects written over make one line that counts them, with the first of them in time.
func TestSayWrittenOver(t *testing.T) {
	at := func(hour int) time.Time { return time.Date(2026, 6, 20, hour, 0, 0, 0, time.UTC) }
	bundle := pipeline.WrittenOver{Key: "a.bundle", VersionID: `x"y`, At: at(3)}
	for _, tc := range []struct {
		over []pipeline.WrittenOver
		want string
	}{
		{nil, ""},
		{[]pipeline.WrittenOver{bundle}, `a.bundle was written over at 2026-06-20T03:00:00Z. What gitdr stored was still there, as version "x\"y", and that is what was read`},
		{[]pipeline.WrittenOver{{Key: "a.bundle", VersionID: "1", At: at(3), Deleted: true}}, `a.bundle was deleted at 2026-06-20T03:00:00Z, which put a marker on top of it. What gitdr stored was still there, as version "1", and that is what was read`},
		{[]pipeline.WrittenOver{{Key: "a.bundle", VersionID: "1"}}, `a.bundle was written over. What gitdr stored was still there, as version "1", and that is what was read`},
		{[]pipeline.WrittenOver{bundle, {Key: "b.lfs.tar", VersionID: "2", At: at(1), Deleted: true}}, `2 objects were written over or deleted, the first at 2026-06-20T01:00:00Z. What gitdr stored was still there underneath, and that is what was read`},
	} {
		if got := pipeline.SayWrittenOver(tc.over); got != tc.want {
			t.Errorf("said:\n%s\nwant:\n%s", got, tc.want)
		}
	}
}
