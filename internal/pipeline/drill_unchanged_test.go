package pipeline_test

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"gitdr.io/gitdr/internal/dest"
	"gitdr.io/gitdr/internal/gitexec"
	"gitdr.io/gitdr/internal/pipeline"
)

// A drill answers for every repository its manifest says is protected, and not only for the ones
// that run copied.
//
// It took the entries with status success alone. A repository skipped as unchanged has its copy
// under an earlier run, so on a night with 37 changes out of 214 the drill restored 37, and on a
// quiet night it restored nothing, exited 0 and proved nothing.

// drillDoc is a drill report as a consumer reads it: from its JSON, by field name.
type drillDoc struct {
	ManifestKey string
	Status      string
	Eligible    int
	Drilled     int
	SampledBy   *string
	Repos       []drillDocRepo
}

type drillDocRepo struct {
	Slug            string
	Status          string
	Error           string
	SourceRefs      int
	BundleRefs      int
	SourceMatch     *bool
	CopyManifestKey *string

	LFSObjectsMissing *int
}

func (d drillDoc) repo(t *testing.T, slug string) drillDocRepo {
	t.Helper()
	for _, r := range d.Repos {
		if r.Slug == slug {
			return r
		}
	}
	t.Fatalf("the report does not name %s: %+v", slug, d)
	return drillDocRepo{}
}

// drillManifest drills the manifest at key and returns the report as a consumer reads it.
func drillManifest(t *testing.T, d dest.Destination, pub ed25519.PublicKey, key string, sample int) (drillDoc, error) {
	t.Helper()
	res, err := pipeline.Drill(context.Background(), pipeline.DrillDeps{
		Dest: d, Git: gitexec.New(nil), PublicKey: pub, ToolVersion: "test",
		Now: func() time.Time { return time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC) },
	}, pipeline.DrillRequest{ManifestKey: key, Sample: sample, WorkDir: t.TempDir()})
	if res == nil {
		t.Fatalf("drill of %s: %v", key, err)
	}
	raw, jsonErr := json.Marshal(res.Report)
	if jsonErr != nil {
		t.Fatal(jsonErr)
	}
	var doc drillDoc
	if jsonErr := json.Unmarshal(raw, &doc); jsonErr != nil {
		t.Fatal(jsonErr)
	}
	return doc, err
}

// allRestored fails unless the drill restored exactly the repositories in from and every one came
// back. from names the manifest that holds each copy, "" for the drilled manifest itself.
func allRestored(t *testing.T, doc drillDoc, err error, from map[string]string) {
	t.Helper()
	if err != nil {
		t.Errorf("drill: %v", err)
	}
	if doc.Status != pipeline.StatusSuccess || doc.Eligible != len(from) || doc.Drilled != len(from) {
		t.Errorf("drill = %s, eligible %d, drilled %d; want success and %d of %d", doc.Status, doc.Eligible, doc.Drilled, len(from), len(from))
	}
	if len(doc.Repos) != len(from) {
		t.Errorf("the report names %d repositories, want %d: %+v", len(doc.Repos), len(from), doc.Repos)
	}
	for _, r := range doc.Repos {
		want, ok := from[r.Slug]
		if !ok {
			t.Errorf("the report names %s, which the manifest does not rely on a copy of", r.Slug)
			continue
		}
		if r.Status != pipeline.StatusSuccess || r.BundleRefs == 0 || r.SourceRefs == 0 || r.SourceMatch == nil || !*r.SourceMatch {
			t.Errorf("%s = %s %q, %d bundle refs, %d source refs, sourceMatch %v; want it restored and matched", r.Slug, r.Status, r.Error, r.BundleRefs, r.SourceRefs, r.SourceMatch)
		}
		var got string
		if r.CopyManifestKey != nil {
			got = *r.CopyManifestKey
			if got == "" {
				t.Errorf("%s: copyManifestKey is there and empty; a copy the drilled manifest holds leaves it out", r.Slug)
			}
		}
		if got != want {
			t.Errorf("%s: the copy was found in %q, want %q", r.Slug, got, want)
		}
	}
}

// removeObjects takes away the objects whose key contains any of parts, as a lifecycle rule or a
// person with delete rights would. Nothing in gitdr can.
func removeObjects(t *testing.T, md *memDest, parts ...string) {
	t.Helper()
	md.mu.Lock()
	defer md.mu.Unlock()
	n := 0
	for key := range md.objs {
		if slices.ContainsFunc(parts, func(p string) bool { return strings.Contains(key, p) }) {
			delete(md.objs, key)
			n++
		}
	}
	if n == 0 {
		t.Fatalf("nothing stored matches %q, so nothing was removed", parts)
	}
}

var firstNight = time.Date(2026, 6, 13, 9, 0, 0, 0, time.UTC)

// night is the time of the nth run, one a day from the first.
func night(n int) time.Time { return firstNight.AddDate(0, 0, n-1) }

func TestADrillOfAQuietNightRestoresEverything(t *testing.T) {
	t.Chdir(t.TempDir())
	md := newMemDest(true)
	pub, signer := drillKeys(t)
	repos := slugRepos("github.com", initFixtureRepo(t), "octo/a", "octo/b", "octo/c")

	first := backupAt(t, md, signer, night(1), repos)
	quiet := backupAt(t, md, signer, night(2), repos)
	for _, e := range quiet.Manifest.Repos {
		if e.Status != pipeline.StatusSkipped {
			t.Fatalf("%s = %s on the second night, want skipped, or this night is not quiet", e.Slug, e.Status)
		}
	}

	doc, err := drillManifest(t, md, pub, quiet.ManifestKey, 0)
	allRestored(t, doc, err, map[string]string{
		"octo/a": first.ManifestKey, "octo/b": first.ManifestKey, "octo/c": first.ManifestKey,
	})
	if doc.ManifestKey != quiet.ManifestKey {
		t.Errorf("the report is about %s, want the manifest that was drilled, %s", doc.ManifestKey, quiet.ManifestKey)
	}
}

func TestADrillOfAMixedNightRestoresTheUnchangedToo(t *testing.T) {
	t.Chdir(t.TempDir())
	md := newMemDest(true)
	pub, signer := drillKeys(t)
	moved := initFixtureRepo(t)
	repos := append(slugRepos("github.com", initFixtureRepo(t), "octo/still", "octo/quiet"),
		slugRepos("github.com", moved, "octo/moved")...)

	first := backupAt(t, md, signer, night(1), repos)
	commit(t, moved, "second.txt", "more")
	mixed := backupAt(t, md, signer, night(2), repos)
	if got := entryFor(t, mixed, "octo/moved").Status; got != pipeline.StatusSuccess {
		t.Fatalf("octo/moved = %s on the second night, want copied", got)
	}

	doc, err := drillManifest(t, md, pub, mixed.ManifestKey, 0)
	allRestored(t, doc, err, map[string]string{
		"octo/moved": "", "octo/quiet": first.ManifestKey, "octo/still": first.ManifestKey,
	})
}

// Each copy is judged by the manifest of the run that made it, however many runs back that is, and
// each of those manifests is read once and not once per repository.
func TestADrillReadsTheManifestOfEachEarlierRunOnce(t *testing.T) {
	t.Chdir(t.TempDir())
	md := newMemDest(true)
	pub, signer := drillKeys(t)
	secondNight, thirdNight := initFixtureRepo(t), initFixtureRepo(t)
	repos := slices.Concat(
		slugRepos("github.com", initFixtureRepo(t), "octo/a1", "octo/a2", "octo/a3"),
		slugRepos("github.com", secondNight, "octo/b1", "octo/b2"),
		slugRepos("github.com", thirdNight, "octo/c1"),
	)
	first := backupAt(t, md, signer, night(1), repos)
	commit(t, secondNight, "second.txt", "more")
	second := backupAt(t, md, signer, night(2), repos)
	commit(t, thirdNight, "third.txt", "more")
	backupAt(t, md, signer, night(3), repos)
	// Two quiet nights after it, whose manifests hold none of the copies.
	backupAt(t, md, signer, night(4), repos)
	last := backupAt(t, md, signer, night(5), repos)

	counted := &countingDest{memDest: md}
	doc, err := drillManifest(t, counted, pub, last.ManifestKey, 0)
	third := "github.com/octo/manifests/20260615T090000Z.manifest.json"
	allRestored(t, doc, err, map[string]string{
		"octo/a1": first.ManifestKey, "octo/a2": first.ManifestKey, "octo/a3": first.ManifestKey,
		"octo/b1": second.ManifestKey, "octo/b2": second.ManifestKey,
		"octo/c1": third,
	})
	// The drilled manifest and the three that made a copy. The fourth night's made none.
	if counted.manifests != 4 {
		t.Errorf("the drill read %d manifests, want 4: its own and one per run that made a copy", counted.manifests)
	}
	if counted.listings != 1 {
		t.Errorf("the drill listed manifests %d times, want once", counted.listings)
	}
}

// A copy relied on is found in one read however often the backup runs, because a run's manifest is
// named for the moment it finished and copiedAt says when the copy was made.
func TestADrillFindsACopyWithoutWalkingEveryRunSince(t *testing.T) {
	t.Chdir(t.TempDir())
	md := newMemDest(true)
	pub, signer := drillKeys(t)
	repos := slugRepos("github.com", initFixtureRepo(t), "octo/a", "octo/b")
	backupAt(t, md, signer, night(1).Add(-24*time.Hour), slugRepos("github.com", repos[0].CloneURL, "octo/other"))
	first := backupAt(t, md, signer, night(1), repos)
	var last *pipeline.BackupResult
	for h := 1; h <= 30; h++ {
		last = backupAt(t, md, signer, night(1).Add(time.Duration(h)*time.Hour), repos)
	}

	counted := &countingDest{memDest: md}
	doc, err := drillManifest(t, counted, pub, last.ManifestKey, 0)
	allRestored(t, doc, err, map[string]string{"octo/a": first.ManifestKey, "octo/b": first.ManifestKey})
	if counted.manifests != 2 || counted.listings != 1 {
		t.Errorf("%d manifest reads and %d listings, want 2 and 1 with 30 runs since the copy", counted.manifests, counted.listings)
	}

	// The manifest that made the copy is gone. The next run's entry says it relied on the same copy,
	// so no later manifest can have made it, and the drill does not read the other 28 to learn that.
	removeObjects(t, md, first.ManifestKey)
	counted = &countingDest{memDest: md}
	doc, err = drillManifest(t, counted, pub, last.ManifestKey, 0)
	if !errors.Is(err, pipeline.ErrDrillFailures) || doc.Drilled != 2 {
		t.Errorf("err = %v, drilled %d; want both repositories failed", err, doc.Drilled)
	}
	if counted.manifests != 2 {
		t.Errorf("%d manifest reads to find that the copy's manifest is gone, want 2", counted.manifests)
	}
}

// A copy the drill cannot stand behind is a failed repository, by name and with the reason. It is
// never left out, and the rest of the drill goes on.
func TestADrillFailsByNameACopyItCannotStandBehind(t *testing.T) {
	const firstManifest = "github.com/octo/manifests/20260613T090000Z.manifest.json"
	for _, tc := range []struct {
		name string
		// harm is done after the second night, to what the first one stored.
		harm func(t *testing.T, md *memDest, signer ed25519.PrivateKey)
		want []string // what the failure says
	}{
		{
			name: "the manifest of the run that made it does not match its signature",
			harm: func(t *testing.T, md *memDest, _ ed25519.PrivateKey) {
				md.mu.Lock()
				defer md.mu.Unlock()
				md.objs[firstManifest] = append(md.objs[firstManifest], ' ')
			},
			want: []string{"no manifest", "2026-06-13T09:00:00Z", firstManifest, "does not match its signature"},
		},
		{
			name: "the manifest of the run that made it was signed by somebody else",
			harm: func(t *testing.T, md *memDest, _ ed25519.PrivateKey) {
				resign(t, md, testSigner(t), firstManifest, func(*pipeline.Manifest) {})
			},
			want: []string{"no manifest", firstManifest, "does not match its signature"},
		},
		{
			name: "the manifest of the run that made it is gone",
			harm: func(t *testing.T, md *memDest, _ ed25519.PrivateKey) { removeObjects(t, md, firstManifest) },
			want: []string{"no manifest", "2026-06-13T09:00:00Z", "github.com/octo/manifests/"},
		},
		{
			name: "the signature of that manifest is gone",
			harm: func(t *testing.T, md *memDest, _ ed25519.PrivateKey) { removeObjects(t, md, firstManifest+".sig") },
			want: []string{"no manifest", firstManifest, "no signature"},
		},
		{
			name: "its bundle is gone",
			harm: func(t *testing.T, md *memDest, _ ed25519.PrivateKey) {
				removeObjects(t, md, "octo/still/2026-06-13/still.bundle")
			},
			want: []string{"github.com/octo/still/2026-06-13/still.bundle"},
		},
		{
			name: "its bundle is not the one its manifest records",
			harm: func(t *testing.T, md *memDest, _ ed25519.PrivateKey) {
				md.mu.Lock()
				defer md.mu.Unlock()
				md.objs["github.com/octo/still/2026-06-13/still.bundle"] = []byte("not that bundle")
			},
			want: []string{"checksum mismatch"},
		},
		{
			name: "the drilled manifest carries other refs than the copy has",
			harm: func(t *testing.T, md *memDest, signer ed25519.PrivateKey) {
				resign(t, md, signer, "github.com/octo/manifests/20260614T090000Z.manifest.json", func(m *pipeline.Manifest) {
					for i := range m.Repos {
						if m.Repos[i].Slug == "octo/still" {
							m.Repos[i].Refs = append(m.Repos[i].Refs, pipeline.RefEntry{Name: "refs/heads/z", Commit: strings.Repeat("1", 40)})
						}
					}
				})
			},
			want: []string{"refs", firstManifest},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			md := newMemDest(true)
			pub, signer := drillKeys(t)
			moved := initFixtureRepo(t)
			repos := append(slugRepos("github.com", initFixtureRepo(t), "octo/still"), slugRepos("github.com", moved, "octo/moved")...)
			if first := backupAt(t, md, signer, night(1), repos); first.ManifestKey != firstManifest {
				t.Fatalf("the first manifest is %s, want %s", first.ManifestKey, firstManifest)
			}
			commit(t, moved, "second.txt", "more")
			second := backupAt(t, md, signer, night(2), repos)
			tc.harm(t, md, signer)

			doc, err := drillManifest(t, md, pub, second.ManifestKey, 0)
			if !errors.Is(err, pipeline.ErrDrillFailures) || doc.Status != pipeline.StatusFailed {
				t.Errorf("drill = %s, %v; want it failed", doc.Status, err)
			}
			if doc.Eligible != 2 || doc.Drilled != 2 {
				t.Errorf("eligible %d, drilled %d; want 2 and 2: a copy that cannot be proved is still counted", doc.Eligible, doc.Drilled)
			}
			still := doc.repo(t, "octo/still")
			if still.Status != pipeline.StatusFailed {
				t.Errorf("octo/still = %s, want failed", still.Status)
			}
			for _, want := range tc.want {
				if !strings.Contains(still.Error, want) {
					t.Errorf("the reason does not say %q:\n%s", want, still.Error)
				}
			}
			if moved := doc.repo(t, "octo/moved"); moved.Status != pipeline.StatusSuccess {
				t.Errorf("octo/moved, copied that night, = %s %q; want it restored", moved.Status, moved.Error)
			}
		})
	}
}

// A store that will not list the earlier manifests has not said the copy is there, so the
// repository fails by name. "Could not tell" is not a third outcome of a restore test.
func TestADrillFailsByNameWhenTheStoreWillNotSayWhereTheCopyIs(t *testing.T) {
	t.Chdir(t.TempDir())
	md := newMemDest(true)
	pub, signer := drillKeys(t)
	repos := slugRepos("github.com", initFixtureRepo(t), "octo/a")
	backupAt(t, md, signer, night(1), repos)
	quiet := backupAt(t, md, signer, night(2), repos)

	doc, err := drillManifest(t, &unlistable{memDest: md, prefix: "github.com/octo/manifests"}, pub, quiet.ManifestKey, 0)
	if !errors.Is(err, pipeline.ErrDrillFailures) || doc.Eligible != 1 || doc.Drilled != 1 {
		t.Errorf("err = %v, eligible %d, drilled %d; want the one repository failed", err, doc.Eligible, doc.Drilled)
	}
	if a := doc.repo(t, "octo/a"); a.Status != pipeline.StatusFailed || !strings.Contains(a.Error, "AccessDenied") {
		t.Errorf("octo/a = %s %q, want failed with the store's refusal", a.Status, a.Error)
	}
}

// unlistable is a store whose credential may not list what is under prefix.
type unlistable struct {
	*memDest
	prefix string
}

func (u *unlistable) List(ctx context.Context, prefix string) ([]dest.Object, error) {
	if strings.HasPrefix(prefix, u.prefix) {
		return nil, fmt.Errorf("list %q: AccessDenied: not authorized to perform s3:ListBucket", prefix)
	}
	return u.memDest.List(ctx, prefix)
}

// A sample is taken from every repository the manifest protects, and the report says how: the first
// ones in slug order, the same ones every time.
func TestASampleIsTakenFromEveryProtectedRepository(t *testing.T) {
	t.Chdir(t.TempDir())
	md := newMemDest(true)
	pub, signer := drillKeys(t)
	moved := initFixtureRepo(t)
	repos := append(slugRepos("github.com", initFixtureRepo(t), "octo/d", "octo/a", "octo/c"), slugRepos("github.com", moved, "octo/b")...)
	first := backupAt(t, md, signer, night(1), repos)
	commit(t, moved, "second.txt", "more")
	second := backupAt(t, md, signer, night(2), repos)

	doc, err := drillManifest(t, md, pub, second.ManifestKey, 2)
	if err != nil {
		t.Fatalf("drill: %v", err)
	}
	if doc.Eligible != 4 || doc.Drilled != 2 || len(doc.Repos) != 2 || doc.Repos[0].Slug != "octo/a" || doc.Repos[1].Slug != "octo/b" {
		t.Fatalf("eligible %d, drilled %d, tried %+v; want octo/a and octo/b out of 4", doc.Eligible, doc.Drilled, doc.Repos)
	}
	if a := doc.repo(t, "octo/a"); a.Status != pipeline.StatusSuccess || a.CopyManifestKey == nil || *a.CopyManifestKey != first.ManifestKey {
		t.Errorf("octo/a = %+v, want it restored from the first night's copy", a)
	}
	if doc.SampledBy == nil || *doc.SampledBy != "slug-order" {
		t.Errorf("sampledBy = %v, want slug-order: the report has to say how the two were picked", doc.SampledBy)
	}

	// A sample as large as the whole is not one.
	doc, err = drillManifest(t, md, pub, second.ManifestKey, 4)
	allRestored(t, doc, err, map[string]string{
		"octo/a": first.ManifestKey, "octo/b": "", "octo/c": first.ManifestKey, "octo/d": first.ManifestKey,
	})
	if doc.SampledBy != nil {
		t.Errorf("sampledBy = %q on a drill of everything, want it absent", *doc.SampledBy)
	}
}

// A drill reads the destination and never the source, so a repository renamed or removed since is
// drilled under the name its manifest gives it, and a later manifest does not answer for a name the
// source no longer lists.
func TestADrillOfARepositoryRenamedOrRemovedSince(t *testing.T) {
	t.Chdir(t.TempDir())
	md := newMemDest(true)
	pub, signer := drillKeys(t)
	dir := initFixtureRepo(t)
	first := backupAt(t, md, signer, night(1), slugRepos("github.com", dir, "octo/kept", "octo/old-name", "octo/removed"))
	second := backupAt(t, md, signer, night(2), slugRepos("github.com", dir, "octo/kept", "octo/old-name", "octo/removed"))
	third := backupAt(t, md, signer, night(3), slugRepos("github.com", dir, "octo/kept", "octo/new-name"))

	doc, err := drillManifest(t, md, pub, second.ManifestKey, 0)
	allRestored(t, doc, err, map[string]string{
		"octo/kept": first.ManifestKey, "octo/old-name": first.ManifestKey, "octo/removed": first.ManifestKey,
	})
	doc, err = drillManifest(t, md, pub, third.ManifestKey, 0)
	allRestored(t, doc, err, map[string]string{"octo/kept": first.ManifestKey, "octo/new-name": ""})
}

// The drilled manifest decides which copy is tested, not the newest one there is.
func TestADrillOfAnOlderNightRestoresTheCopyThatNightReliedOn(t *testing.T) {
	t.Chdir(t.TempDir())
	md := newMemDest(true)
	pub, signer := drillKeys(t)
	dir := initFixtureRepo(t)
	repos := slugRepos("github.com", dir, "octo/a")
	first := backupAt(t, md, signer, night(1), repos)
	second := backupAt(t, md, signer, night(2), repos)
	commit(t, dir, "second.txt", "more")
	backupAt(t, md, signer, night(3), repos)

	doc, err := drillManifest(t, md, pub, second.ManifestKey, 0)
	allRestored(t, doc, err, map[string]string{"octo/a": first.ManifestKey})
}

// The other reasons to skip. A same-day rerun relies on that day's first copy, which the drill
// restores. A repository with no commits has metadata and no history, so there is nothing to
// restore, and it is not counted, on the night it was found empty or on a rerun of it.
func TestADrillTellsTheReasonsToSkipApart(t *testing.T) {
	t.Chdir(t.TempDir())
	md := newMemDest(true)
	pub, signer := drillKeys(t)
	repos := append(slugRepos("github.com", initFixtureRepo(t), "octo/full"), slugRepos("github.com", initEmptyRepo(t), "octo/empty")...)
	first := backupAt(t, md, signer, night(1), repos)
	rerun := backupAt(t, md, signer, night(1).Add(3*time.Hour), repos)
	for _, slug := range []string{"octo/full", "octo/empty"} {
		if e := entryFor(t, rerun, slug); e.Reason != pipeline.ReasonResume {
			t.Fatalf("%s = %s %q on the rerun, want skipped as %q", slug, e.Status, e.Reason, pipeline.ReasonResume)
		}
	}

	doc, err := drillManifest(t, md, pub, first.ManifestKey, 0)
	allRestored(t, doc, err, map[string]string{"octo/full": ""})
	doc, err = drillManifest(t, md, pub, rerun.ManifestKey, 0)
	allRestored(t, doc, err, map[string]string{"octo/full": first.ManifestKey})
}

// The manifests of every engine there has been. Up to v0.1.20 a same-day rerun recorded neither
// refs nor copiedAt, before v0.1.13 no entry did, and before v0.1.7 a skip had no reason. The copy
// is then found by the date of the run, as a restore by date finds it.
func TestADrillFollowsASkipThatRecordsNoTimeOfTheCopy(t *testing.T) {
	for _, tc := range []struct {
		name, schema, reason string
		refs                 bool // the engine recorded what the source advertised
	}{
		{"v5, up to v0.1.20", "gitdr.manifest/v5", pipeline.ReasonResume, true},
		{"v3", "gitdr.manifest/v3", pipeline.ReasonResume, true},
		{"v2", "gitdr.manifest/v2", pipeline.ReasonResume, false},
		{"v2, before v0.1.7", "gitdr.manifest/v2", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			md := newMemDest(true)
			pub, signer := drillKeys(t)
			repos := slugRepos("github.com", initFixtureRepo(t), "octo/a")
			first := backupAt(t, md, signer, night(1), repos)
			rerun := backupAt(t, md, signer, night(1).Add(3*time.Hour), repos)
			resign(t, md, signer, first.ManifestKey, func(m *pipeline.Manifest) {
				m.Schema = tc.schema
				if !tc.refs {
					m.Repos[0].Refs, m.Repos[0].CopiedAt = nil, nil
				}
			})
			resign(t, md, signer, rerun.ManifestKey, func(m *pipeline.Manifest) {
				m.Schema = tc.schema
				m.Repos[0].Reason, m.Repos[0].Refs, m.Repos[0].CopiedAt = tc.reason, nil, nil
			})

			counted := &countingDest{memDest: md}
			doc, err := drillManifest(t, counted, pub, rerun.ManifestKey, 0)
			if err != nil || doc.Eligible != 1 || doc.Drilled != 1 {
				t.Fatalf("drill: %v, eligible %d, drilled %d; want the first run's copy restored: %+v", err, doc.Eligible, doc.Drilled, doc.Repos)
			}
			if counted.manifests != 2 {
				t.Errorf("the drill read %d manifests, want 2: the one it drills and the one that made the copy, once each", counted.manifests)
			}
			a := doc.repo(t, "octo/a")
			if a.Status != pipeline.StatusSuccess || a.CopyManifestKey == nil || *a.CopyManifestKey != first.ManifestKey {
				t.Errorf("octo/a = %+v, want it restored from the first run's copy", a)
			}
			// Null when the copy's run recorded no refs, as for any copy that old.
			if (a.SourceMatch != nil) != tc.refs || (a.SourceRefs > 0) != tc.refs {
				t.Errorf("sourceMatch %v with %d source refs, want them recorded: %v", a.SourceMatch, a.SourceRefs, tc.refs)
			}

			// And with the first run's manifest gone it is a failed repository, not one left out.
			removeObjects(t, md, first.ManifestKey)
			doc, err = drillManifest(t, md, pub, rerun.ManifestKey, 0)
			if !errors.Is(err, pipeline.ErrDrillFailures) || doc.Eligible != 1 || doc.repo(t, "octo/a").Status != pipeline.StatusFailed {
				t.Errorf("err = %v, report %+v; want octo/a failed by name", err, doc)
			}
		})
	}
}

// A copy filed under the date its run started and finished after midnight. copiedAt is then a day
// later than the folder the copy is in, and the folder comes from the manifest that made it.
func TestADrillFollowsACopyThatCrossedMidnight(t *testing.T) {
	t.Chdir(t.TempDir())
	md := newMemDest(true)
	pub, signer := drillKeys(t)
	repos := slugRepos("github.com", initFixtureRepo(t), "octo/hello")
	clock := &stoppedClock{at: time.Date(2026, 6, 13, 23, 59, 50, 0, time.UTC)}
	first, err := pipeline.Backup(context.Background(), pipeline.BackupDeps{
		Config: testConfig(), Dest: md, Git: gitexec.New(nil), SigningKey: signer, ToolVersion: "test", Now: clock.now,
		Source: &midnightSource{fixtureSource: &fixtureSource{repos: repos}, clock: clock, after: time.Date(2026, 6, 14, 0, 0, 5, 0, time.UTC)},
	})
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	if e := first.Manifest.Repos[0]; e.CopiedAt.Day() != 14 || !strings.Contains(e.Artifacts[0].Key, "/2026-06-13/") {
		t.Fatalf("copied at %s into %s; want a copy that crossed midnight", e.CopiedAt, e.Artifacts[0].Key)
	}
	quiet := backupAt(t, md, signer, time.Date(2026, 6, 15, 9, 0, 0, 0, time.UTC), repos)

	doc, err := drillManifest(t, md, pub, quiet.ManifestKey, 0)
	allRestored(t, doc, err, map[string]string{"octo/hello": first.ManifestKey})
}

// A bucket that several namespaces share, and jobs of different scopes that file their manifests in
// different places. A copy a job over one subgroup made is relied on by a run over the whole group,
// whose manifest is filed a level up, and the drill of that run finds it where a restore would.
func TestADrillFollowsACopyFiledUnderAnotherNamespace(t *testing.T) {
	t.Chdir(t.TempDir())
	md := newMemDest(true)
	pub, signer := drillKeys(t)
	dir := initFixtureRepo(t)
	group := slugRepos("gitlab.com", dir, "acme/app", "acme/platform/api", "acme/platform/web")
	// Somebody else's repositories of the same names, in the same bucket.
	backupAt(t, md, signer, night(1), slugRepos("gitlab.com", dir, "other/app", "other/platform/api"))
	backupAt(t, md, signer, night(1), slugRepos("github.com", dir, "acme/app"))

	sub := backupAt(t, md, signer, night(1), group[1:])
	if want := "gitlab.com/acme/platform/manifests/20260613T090000Z.manifest.json"; sub.ManifestKey != want {
		t.Fatalf("the subgroup's manifest is %s, want %s", sub.ManifestKey, want)
	}
	whole := backupAt(t, md, signer, night(1).Add(time.Hour), group)
	if want := "gitlab.com/acme/manifests/20260613T100000Z.manifest.json"; whole.ManifestKey != want {
		t.Fatalf("the group's manifest is %s, want %s", whole.ManifestKey, want)
	}
	quiet := backupAt(t, md, signer, night(2), group)

	counted := &countingDest{memDest: md}
	doc, err := drillManifest(t, counted, pub, quiet.ManifestKey, 0)
	allRestored(t, doc, err, map[string]string{
		"acme/app": whole.ManifestKey, "acme/platform/api": sub.ManifestKey, "acme/platform/web": sub.ManifestKey,
	})
	if counted.manifests != 3 || counted.listings != 2 {
		t.Errorf("%d manifest reads and %d listings, want 3 and 2: each manifest and each directory once", counted.manifests, counted.listings)
	}
}

// Without a public key a drill checks no signature, the earlier manifests' included, and the report
// says so. It still answers for every repository.
func TestAnUnsignedDrillFollowsTheEarlierCopiesToo(t *testing.T) {
	t.Chdir(t.TempDir())
	md := newMemDest(true)
	_, signer := drillKeys(t)
	repos := slugRepos("github.com", initFixtureRepo(t), "octo/a")
	first := backupAt(t, md, signer, night(1), repos)
	quiet := backupAt(t, md, signer, night(2), repos)
	removeObjects(t, md, ".manifest.json.sig")

	doc, err := drillManifest(t, md, nil, quiet.ManifestKey, 0)
	allRestored(t, doc, err, map[string]string{"octo/a": first.ManifestKey})
}

// The next night's copy is not taken for the one a skip relies on because it is nearer the drilled
// run: two jobs over the same repositories, one of which named a recopy.
func TestADrillTellsTwoCopiesOfOneRepositoryApart(t *testing.T) {
	t.Chdir(t.TempDir())
	md := newMemDest(true)
	pub, signer := drillKeys(t)
	repos := slugRepos("github.com", initFixtureRepo(t), "octo/a", "octo/b")
	first := backupAt(t, md, signer, night(1), repos)
	recopied, _, err := runLogged(md, recopyConfig("octo/a"), signer, night(2), repos)
	if err != nil {
		t.Fatal(err)
	}
	quiet := backupAt(t, md, signer, night(3), repos)

	doc, err := drillManifest(t, md, pub, quiet.ManifestKey, 0)
	allRestored(t, doc, err, map[string]string{"octo/a": recopied.ManifestKey, "octo/b": first.ManifestKey})
}
