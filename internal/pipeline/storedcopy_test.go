package pipeline_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gitdr.io/gitdr/internal/config"
	"gitdr.io/gitdr/internal/dest"
	"gitdr.io/gitdr/internal/gitexec"
	"gitdr.io/gitdr/internal/logging"
	"gitdr.io/gitdr/internal/pipeline"
	"gitdr.io/gitdr/internal/source"
)

// A repository is skipped as unchanged only while its copy is still in the destination.
//
// The skip compared refs and the age of the copy and never asked the store. With the bundle gone, to
// a lifecycle rule, to a person emptying a folder, to a lock that was never there, every run
// reported the repository as protected for up to thirty days while nothing was stored for it.

// askedDest is a store that records what a backup asks it about, and can refuse to answer.
type askedDest struct {
	*memDest
	// listing and fetching refuse a request by returning an error; nil refuses none.
	listing  func(ctx context.Context, prefix string) error
	fetching func(key string) error

	askMu    sync.Mutex
	lists    map[string]int // by prefix
	gets     []string
	listsNow int // of a repository's folders, not of manifests
	mostNow  int
}

func (d *askedDest) List(ctx context.Context, prefix string) ([]dest.Object, error) {
	folder := !strings.Contains(prefix, "/manifests")
	d.askMu.Lock()
	if d.lists == nil {
		d.lists = map[string]int{}
	}
	d.lists[prefix]++
	if folder {
		d.listsNow++
		d.mostNow = max(d.mostNow, d.listsNow)
	}
	d.askMu.Unlock()
	if folder {
		defer func() {
			// Long enough that listings made at once overlap, and are seen to.
			time.Sleep(5 * time.Millisecond)
			d.askMu.Lock()
			d.listsNow--
			d.askMu.Unlock()
		}()
	}
	if d.listing != nil {
		if err := d.listing(ctx, prefix); err != nil {
			return nil, err
		}
	}
	return d.memDest.List(ctx, prefix)
}

func (d *askedDest) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	d.askMu.Lock()
	d.gets = append(d.gets, key)
	d.askMu.Unlock()
	if d.fetching != nil {
		if err := d.fetching(key); err != nil {
			return nil, err
		}
	}
	return d.memDest.Get(ctx, key)
}

// backupInto is backupAt over a store that wraps md, with the run's log beside its result.
func backupInto(ctx context.Context, d dest.Destination, md *memDest, cfg *config.Config, signer ed25519.PrivateKey, at time.Time, repos []source.Repo) (*pipeline.BackupResult, string, error) {
	md.storeAt(at)
	var logged bytes.Buffer
	res, err := pipeline.Backup(ctx, pipeline.BackupDeps{
		Config: cfg, Source: &fixtureSource{repos: repos}, Dest: d, Git: gitexec.New(nil),
		SigningKey: signer, ToolVersion: "test", Now: func() time.Time { return at },
		Logger: logging.New("info", "json", &logged),
	})
	return res, logged.String(), err
}

// warningsSaying is the WARN lines of a JSON log that contain text.
func warningsSaying(t *testing.T, log, text string) []string {
	t.Helper()
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(log), "\n") {
		var l struct{ Level string }
		if err := json.Unmarshal([]byte(line), &l); err != nil {
			t.Fatalf("a log line that is not JSON: %q", line)
		}
		if l.Level == "WARN" && strings.Contains(line, text) {
			out = append(out, line)
		}
	}
	return out
}

func TestADeletedBundleIsCopiedAgainUnderTheNewDate(t *testing.T) {
	t.Chdir(t.TempDir())
	md := newMemDest(true)
	pub, signer := drillKeys(t)
	repos := slugRepos("github.com", initFixtureRepo(t), "octo/kept", "octo/lost")
	first := backupAt(t, md, signer, night(1), repos)
	const gone = "github.com/octo/lost/2026-06-13/lost.bundle"
	removeObjects(t, md, gone)

	second, logs, err := runLogged(md, recopyConfig(), signer, night(2), repos)
	if err != nil {
		t.Fatalf("the run that found the bundle gone: %v", err)
	}
	lost := entryFor(t, second, "octo/lost")
	if lost.Status != pipeline.StatusSuccess {
		t.Errorf("octo/lost = %s %q; its copy is gone, want it copied again", lost.Status, lost.Reason)
	}
	if got := storedNames(md, "github.com/octo/lost/2026-06-14/"); !slices.Equal(got, []string{"lost.bundle", "lost.meta.json", "lost.sha256"}) {
		t.Errorf("octo/lost has %v under 2026-06-14, want a whole copy", got)
	}
	if got := warnings(t, logs, "octo/lost"); len(got) != 1 || !strings.Contains(got[0], gone) {
		t.Errorf("want one warning that names octo/lost and %s:\n%s", gone, logs)
	}
	if kept := entryFor(t, second, "octo/kept"); kept.Status != pipeline.StatusSkipped || kept.Reason != pipeline.ReasonUnchanged+" 2026-06-13" {
		t.Errorf("octo/kept = %s %q, want skipped as %q", kept.Status, kept.Reason, pipeline.ReasonUnchanged+" 2026-06-13")
	}
	if got := warnings(t, logs, "octo/kept"); len(got) != 0 {
		t.Errorf("octo/kept, whose copy is there, was warned about:\n%s", strings.Join(got, "\n"))
	}
	doc, err := drillManifest(t, md, pub, second.ManifestKey, 0)
	allRestored(t, doc, err, map[string]string{"octo/kept": first.ManifestKey, "octo/lost": ""})

	// The night after relies on the new copy, and the drill restores that one.
	third := backupAt(t, md, signer, night(3), repos)
	if e := entryFor(t, third, "octo/lost"); e.Status != pipeline.StatusSkipped || e.Reason != pipeline.ReasonUnchanged+" 2026-06-14" {
		t.Errorf("the night after, octo/lost = %s %q, want skipped as %q", e.Status, e.Reason, pipeline.ReasonUnchanged+" 2026-06-14")
	}
	doc, err = drillManifest(t, md, pub, third.ManifestKey, 0)
	allRestored(t, doc, err, map[string]string{"octo/kept": first.ManifestKey, "octo/lost": second.ManifestKey})
}

// A copy is there when every artifact its run recorded is: the bundle and its checksum, without
// which nothing restores, the LFS archive when there is one, and the metadata, which the source
// cannot give again as it was that night.
func TestASkipNeedsEveryArtifactOfTheCopy(t *testing.T) {
	requireLFS(t)
	dir, _ := initLFSFixture(t)
	t.Chdir(t.TempDir())
	signer := testSigner(t)
	repos := slugRepos("github.com", dir, "octo/hello")
	// What the bucket holds on the night after the copy, whose newest manifest records it, and on the
	// one after that, when an earlier manifest does.
	stored := map[int]map[string][]byte{}
	before := newMemDest(true)
	for _, n := range []int{2, 3} {
		backupAt(t, before, signer, night(n-1), repos)
		stored[n] = maps.Clone(before.objs)
	}

	const folder = "github.com/octo/hello/2026-06-13/"
	for _, tc := range []struct {
		name    string
		gone    string
		missing string // the key the warning names
	}{
		{"the bundle", folder + "hello.bundle", folder + "hello.bundle"},
		{"the checksum", folder + "hello.sha256", folder + "hello.sha256"},
		{"the metadata", folder + "hello.meta.json", folder + "hello.meta.json"},
		{"the lfs archive", folder + "hello.lfs.tar", folder + "hello.lfs.tar"},
		{"the whole folder", folder, folder + "hello.bundle"},
	} {
		for n, objs := range stored {
			t.Run(fmt.Sprintf("%s, found on night %d", tc.name, n), func(t *testing.T) {
				md := newMemDest(true)
				md.objs = maps.Clone(objs)
				removeObjects(t, md, tc.gone)

				res, logs, err := runLogged(md, recopyConfig(), signer, night(n), repos)
				if err != nil {
					t.Fatalf("backup: %v", err)
				}
				if e := entryFor(t, res, "octo/hello"); e.Status != pipeline.StatusSuccess || len(e.Artifacts) != 4 {
					t.Errorf("octo/hello = %s %q with %d artifacts, want a whole new copy", e.Status, e.Reason, len(e.Artifacts))
				}
				if got := warnings(t, logs, "octo/hello"); len(got) != 1 || !strings.Contains(got[0], tc.missing) {
					t.Errorf("want one warning that names %s:\n%s", tc.missing, logs)
				}
			})
		}
	}
}

// A rerun later the same day looks under the date first and finds nothing there. The copy it would
// have relied on is asked for like any other, and made again under the same date, whose keys are free.
func TestACopyDeletedTheSameDayIsMadeAgainByARerun(t *testing.T) {
	t.Chdir(t.TempDir())
	md := newMemDest(true)
	pub, signer := drillKeys(t)
	repos := slugRepos("github.com", initFixtureRepo(t), "octo/hello")
	backupAt(t, md, signer, night(1), repos)
	removeObjects(t, md, "github.com/octo/hello/2026-06-13/")

	rerun, logs, err := runLogged(md, recopyConfig(), signer, night(1).Add(3*time.Hour), repos)
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	if e := entryFor(t, rerun, "octo/hello"); e.Status != pipeline.StatusSuccess || len(warnings(t, logs, "octo/hello")) != 1 {
		t.Errorf("octo/hello = %s %q, want it copied again with one warning:\n%s", e.Status, e.Reason, logs)
	}
	doc, err := drillManifest(t, md, pub, rerun.ManifestKey, 0)
	allRestored(t, doc, err, map[string]string{"octo/hello": ""})
}

// Asked for a copy and refused, the store has not said the copy is gone. The skip stands, since
// copying an organisation again every night over a missing permission helps nobody, and the run
// says once, for all of them, that it could not look and what would let it.
func TestAStoreThatWillNotSayKeepsTheSkipAndTheRunSaysSoOnce(t *testing.T) {
	for _, tc := range []struct{ store, permission string }{
		{"s3", "s3:ListBucket"},
		{"gcs", "storage.objects.list"},
		{"azure", "Storage Blob Data Reader"},
	} {
		t.Run(tc.store, func(t *testing.T) {
			t.Chdir(t.TempDir())
			md := newMemDest(true)
			signer := testSigner(t)
			repos := slugRepos("github.com", initFixtureRepo(t), "octo/a", "octo/b", "octo/c")
			backupAt(t, md, signer, night(1), repos)

			d := &askedDest{memDest: md, listing: func(_ context.Context, prefix string) error {
				if strings.HasSuffix(prefix, "/2026-06-13/") {
					return errors.New("AccessDenied")
				}
				return nil
			}}
			cfg := recopyConfig()
			cfg.Destination.Type = tc.store
			res, logs, err := backupInto(context.Background(), d, md, cfg, signer, night(2), repos)
			if err != nil {
				t.Fatalf("a store that would not say failed the run: %v", err)
			}
			for _, r := range repos {
				if e := entryFor(t, res, r.Slug()); e.Status != pipeline.StatusSkipped || e.Reason != pipeline.ReasonUnchanged+" 2026-06-13" {
					t.Errorf("%s = %s %q, want the skip kept", r.Slug(), e.Status, e.Reason)
				}
			}
			got := warningsSaying(t, logs, tc.permission)
			if len(got) != 1 {
				t.Fatalf("%d warnings name %s, want one for the whole run:\n%s", len(got), tc.permission, logs)
			}
			var line struct{ Count int }
			if err := json.Unmarshal([]byte(got[0]), &line); err != nil || line.Count != 3 || !strings.Contains(got[0], "AccessDenied") {
				t.Errorf("the warning has count %d, want 3 and the store's answer:\n%s", line.Count, got[0])
			}
		})
	}
}

// One listing per unchanged repository and nothing else: no artifact is read, a repository that
// moved is not asked about, each manifest is read once, and no more listings are open at a time than
// the run has repositories in flight.
func TestAskingForACopyCostsOneListingPerUnchangedRepository(t *testing.T) {
	t.Chdir(t.TempDir())
	md := newMemDest(true)
	signer := testSigner(t)
	moved := initFixtureRepo(t)
	still := []string{"octo/a", "octo/b", "octo/c", "octo/d", "octo/e", "octo/f"}
	repos := append(slugRepos("github.com", initFixtureRepo(t), still...), slugRepos("github.com", moved, "octo/moved")...)
	first := backupAt(t, md, signer, night(1), repos)

	// The night after, the manifest that decides the skips is the one that records the copies.
	d := &askedDest{memDest: md}
	second, _, err := backupInto(context.Background(), d, md, recopyConfig(), signer, night(2), repos)
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	slices.Sort(d.gets)
	if want := []string{first.ManifestKey, first.ManifestKey + ".sig"}; !slices.Equal(d.gets, want) || d.lists["github.com/octo/manifests/"] != 1 {
		t.Errorf("night 2 read %q and listed the manifests %d times, want %q and once", d.gets, d.lists["github.com/octo/manifests/"], want)
	}

	commit(t, moved, "second.txt", "more")
	cfg := recopyConfig()
	cfg.Backup.Concurrency = 2
	d = &askedDest{memDest: md}
	res, _, err := backupInto(context.Background(), d, md, cfg, signer, night(3), repos)
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	want := map[string]int{"github.com/octo/manifests/": d.lists["github.com/octo/manifests/"]}
	for _, slug := range still {
		if e := entryFor(t, res, slug); e.Status != pipeline.StatusSkipped {
			t.Errorf("%s = %s %q, want skipped", slug, e.Status, e.Error)
		}
		want["github.com/"+slug+"/2026-06-13/"] = 1 // the copy
		want["github.com/"+slug+"/2026-06-15/"] = 1 // this run's date, for a same-day rerun
	}
	want["github.com/octo/moved/2026-06-15/"] = 1
	for prefix, n := range d.lists {
		if n != want[prefix] {
			t.Errorf("listed %s %d times, want %d", prefix, n, want[prefix])
		}
	}
	for prefix := range want {
		if d.lists[prefix] == 0 {
			t.Errorf("never listed %s", prefix)
		}
	}
	if n := d.lists["github.com/octo/manifests/"]; n > 2 {
		t.Errorf("listed the manifests %d times in one run, want at most 2", n)
	}
	// The newest manifest, which decides the skips, and the one of the run that made the copies.
	slices.Sort(d.gets)
	if want := []string{first.ManifestKey, first.ManifestKey + ".sig", second.ManifestKey, second.ManifestKey + ".sig"}; !slices.Equal(d.gets, want) {
		t.Errorf("the run read %q, want %q", d.gets, want)
	}
	if d.mostNow > 2 {
		t.Errorf("%d listings were open at once, with backup.concurrency 2", d.mostNow)
	}
}

// A repository named for a recopy is copied whatever its last copy looks like, so nothing is asked
// about that copy.
func TestARecopyDoesNotAskForTheCopyItReplaces(t *testing.T) {
	t.Chdir(t.TempDir())
	md := newMemDest(true)
	signer := testSigner(t)
	repos := slugRepos("github.com", initFixtureRepo(t), "octo/named", "octo/other")
	backupAt(t, md, signer, night(1), repos)

	d := &askedDest{memDest: md}
	if _, _, err := backupInto(context.Background(), d, md, recopyConfig("octo/named"), signer, night(2), repos); err != nil {
		t.Fatalf("backup: %v", err)
	}
	if n := d.lists["github.com/octo/named/2026-06-13/"]; n != 0 {
		t.Errorf("the copy a recopy replaces was asked for %d times, want none", n)
	}
	if n := d.lists["github.com/octo/other/2026-06-13/"]; n != 1 {
		t.Errorf("the copy the other skip relies on was asked for %d times, want once", n)
	}
}

// A copy no manifest vouches for is not one a skip can rely on: restore and drill both go by the
// manifest of the run that made it. Gone or refused, the repository is copied again. A manifest the
// store would not hand over has not said either, and the skip stands.
func TestASkipNeedsTheManifestThatRecordsTheCopy(t *testing.T) {
	const made = "github.com/octo/manifests/20260613T090000Z.manifest.json"
	for _, tc := range []struct {
		name     string
		harm     func(t *testing.T, md *memDest, signer ed25519.PrivateKey) // done after the second night
		fetching func(key string) error
		copied   bool
	}{
		{
			name:   "it is gone",
			harm:   func(t *testing.T, md *memDest, _ ed25519.PrivateKey) { removeObjects(t, md, made) },
			copied: true,
		},
		{
			name:   "its signature is gone",
			harm:   func(t *testing.T, md *memDest, _ ed25519.PrivateKey) { removeObjects(t, md, made+".sig") },
			copied: true,
		},
		{
			name: "it does not match its signature",
			harm: func(t *testing.T, md *memDest, _ ed25519.PrivateKey) {
				md.mu.Lock()
				defer md.mu.Unlock()
				md.objs[made] = append(md.objs[made], ' ')
			},
			copied: true,
		},
		{
			name: "it records no bundle",
			harm: func(t *testing.T, md *memDest, signer ed25519.PrivateKey) {
				resign(t, md, signer, made, func(m *pipeline.Manifest) {
					for i := range m.Repos {
						m.Repos[i].Artifacts = nil
					}
				})
			},
			copied: true,
		},
		{
			name: "the store will not hand it over",
			harm: func(*testing.T, *memDest, ed25519.PrivateKey) {},
			fetching: func(key string) error {
				if key == made {
					return errors.New("SlowDown: reduce your request rate")
				}
				return nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			md := newMemDest(true)
			signer := testSigner(t)
			repos := slugRepos("github.com", initFixtureRepo(t), "octo/a", "octo/b")
			backupAt(t, md, signer, night(1), repos)
			backupAt(t, md, signer, night(2), repos)
			tc.harm(t, md, signer)

			d := &askedDest{memDest: md, fetching: tc.fetching}
			res, logs, err := backupInto(context.Background(), d, md, recopyConfig(), signer, night(3), repos)
			if err != nil {
				t.Fatalf("backup: %v", err)
			}
			for _, slug := range []string{"octo/a", "octo/b"} {
				e := entryFor(t, res, slug)
				if copied := e.Status == pipeline.StatusSuccess; copied != tc.copied {
					t.Errorf("%s = %s %q, want copied again: %v", slug, e.Status, e.Reason, tc.copied)
				}
				if warned := len(warnings(t, logs, slug)) == 1; warned != tc.copied {
					t.Errorf("one warning names %s: %v, want %v:\n%s", slug, warned, tc.copied, logs)
				}
			}
			if !tc.copied && len(warningsSaying(t, logs, "SlowDown")) == 0 {
				t.Errorf("nothing says the copies could not be checked:\n%s", logs)
			}
		})
	}
}

// The copy is looked for where its run filed it, which for a run that crossed midnight is the folder
// of the day before copiedAt. Looking under copiedAt's own date would find nothing there, and
// copy the repository again every night.
func TestASkipFindsACopyThatCrossedMidnight(t *testing.T) {
	t.Chdir(t.TempDir())
	md := newMemDest(true)
	signer := testSigner(t)
	repos := slugRepos("github.com", initFixtureRepo(t), "octo/hello")
	clock := &stoppedClock{at: time.Date(2026, 6, 13, 23, 59, 50, 0, time.UTC)}
	if _, err := pipeline.Backup(context.Background(), pipeline.BackupDeps{
		Config: testConfig(), Dest: md, Git: gitexec.New(nil), SigningKey: signer, ToolVersion: "test", Now: clock.now,
		Source: &midnightSource{fixtureSource: &fixtureSource{repos: repos}, clock: clock, after: time.Date(2026, 6, 14, 0, 0, 5, 0, time.UTC)},
	}); err != nil {
		t.Fatalf("backup: %v", err)
	}
	for n := 3; n <= 4; n++ {
		res, logs, err := runLogged(md, recopyConfig(), signer, night(n), repos)
		if err != nil {
			t.Fatal(err)
		}
		if e := entryFor(t, res, "octo/hello"); e.Status != pipeline.StatusSkipped || len(warnings(t, logs, "octo/hello")) != 0 {
			t.Errorf("night %d: octo/hello = %s %q, want skipped with no warning:\n%s", n, e.Status, e.Reason, logs)
		}
	}
}

// A run stopped while it asks for a copy has not finished with that repository, and records it like
// any other it was stopped in the middle of, not as a store that would not say.
func TestARunStoppedWhileItAsksForACopySaysItWasStopped(t *testing.T) {
	t.Chdir(t.TempDir())
	md := newMemDest(true)
	signer := testSigner(t)
	repos := slugRepos("github.com", initFixtureRepo(t), "octo/a")
	backupAt(t, md, signer, night(1), repos)

	ctx, stop := context.WithCancelCause(context.Background())
	defer stop(nil)
	d := &askedDest{memDest: md, listing: func(ctx context.Context, prefix string) error {
		if prefix != "github.com/octo/a/2026-06-13/" {
			return nil
		}
		stop(errors.New("terminated signal received"))
		<-ctx.Done()
		return ctx.Err()
	}}
	res, logs, err := backupInto(ctx, d, md, recopyConfig(), signer, night(2), repos)
	if err == nil {
		t.Error("a stopped run reported success")
	}
	if e := entryFor(t, res, "octo/a"); e.Status != pipeline.StatusFailed || !strings.HasPrefix(e.Error, "stopped before it finished") {
		t.Errorf("octo/a = %s %q %q, want failed as stopped", e.Status, e.Reason, e.Error)
	}
	if got := warningsSaying(t, logs, "s3:ListBucket"); len(got) != 0 {
		t.Errorf("a stop was reported as a missing permission:\n%s", strings.Join(got, "\n"))
	}
}
