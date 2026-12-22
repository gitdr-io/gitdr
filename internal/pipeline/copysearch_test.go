package pipeline

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"gitdr.io/gitdr/internal/crypto"
)

// fileRun stores the manifest of a run that finished at finished, signed with runKey, and returns
// its key.
func fileRun(t *testing.T, objs map[string][]byte, finished time.Time, entries ...RepoEntry) string {
	t.Helper()
	raw, err := json.Marshal(&Manifest{Schema: ManifestSchema, FinishedAt: finished, Repos: entries})
	if err != nil {
		t.Fatal(err)
	}
	key := "github.com/octo/manifests/" + finished.UTC().Format(manifestStamp) + manifestSuffix
	objs[key] = raw
	objs[key+".sig"] = []byte(base64.StdEncoding.EncodeToString(crypto.Sign(runKey, raw)))
	return key
}

// A skip says when the copy it relies on was made, and a run names its manifest for when it finished.
// So the search starts at that moment and reads on from there, and it stops at the first run that
// relied on the copy, at its bound, or at the run that asks.
func TestACopyIsLookedForFromTheMomentItWasMade(t *testing.T) {
	copiedAt := time.Date(2026, 6, 13, 9, 0, 0, 700_000_000, time.UTC)
	made := RepoEntry{Slug: "octo/a", Status: StatusSuccess, CopiedAt: &copiedAt}
	reliedOn := RepoEntry{Slug: "octo/a", Status: StatusSkipped, Reason: ReasonUnchanged + " 2026-06-13", CopiedAt: &copiedAt}
	// n jobs over another repository, a minute apart, that filed theirs before the run finished.
	jobs := func(t *testing.T, objs map[string][]byte, n int) {
		for i := range n {
			fileRun(t, objs, copiedAt.Add(time.Duration(i+1)*time.Minute), RepoEntry{Slug: "octo/other", Status: StatusSuccess})
		}
	}
	for _, tc := range []struct {
		name  string
		file  func(t *testing.T, objs map[string][]byte) string // returns the manifest to find, "" for none
		reads int
	}{
		{"the run finished within the second", func(t *testing.T, objs map[string][]byte) string {
			return fileRun(t, objs, copiedAt.Add(100*time.Millisecond), made)
		}, 1},
		{"other jobs filed theirs while it ran", func(t *testing.T, objs map[string][]byte) string {
			jobs(t, objs, maxManifestsPerCopy-1)
			return fileRun(t, objs, copiedAt.Add(12*time.Hour), made)
		}, maxManifestsPerCopy},
		{"more of them than the search reads", func(t *testing.T, objs map[string][]byte) string {
			jobs(t, objs, maxManifestsPerCopy)
			fileRun(t, objs, copiedAt.Add(12*time.Hour), made)
			return ""
		}, maxManifestsPerCopy},
		{"a job copied the repository again before the run finished", func(t *testing.T, objs map[string][]byte) string {
			again := copiedAt.Add(time.Hour)
			fileRun(t, objs, again, RepoEntry{Slug: "octo/a", Status: StatusSuccess, CopiedAt: &again})
			return fileRun(t, objs, copiedAt.Add(12*time.Hour), made)
		}, 2},
		{"it is gone, and the runs after it relied on the copy", func(t *testing.T, objs map[string][]byte) string {
			for d := 1; d <= 5; d++ {
				fileRun(t, objs, copiedAt.AddDate(0, 0, d), reliedOn)
			}
			return ""
		}, 1},
		{"it is named later than the run that asks", func(t *testing.T, objs map[string][]byte) string {
			fileRun(t, objs, copiedAt.AddDate(0, 0, 8), made)
			return ""
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &countingStub{stubDest: stubDest{objs: map[string][]byte{}}}
			// An earlier copy of the same repository, which is not the one asked for.
			earlier := copiedAt.AddDate(0, 0, -1)
			fileRun(t, d.objs, earlier, RepoEntry{Slug: "octo/a", Status: StatusSuccess, CopiedAt: &earlier})
			want := tc.file(t, d.objs)

			s := newCopySearch(d, runPub, nil, nil)
			for range 2 { // the second time from what the first one read
				found, rep, err := s.madeAt(context.Background(), []string{"github.com/octo/manifests"}, "octo/a", copiedAt, copiedAt.AddDate(0, 0, 7))
				if err != nil {
					t.Fatal(err)
				}
				var got string
				if found != nil {
					got = found.manifestKey
				}
				if got != want {
					t.Errorf("found the copy in %q, want %q", got, want)
				}
				if rep.seen != tc.reads || d.gets != tc.reads {
					t.Errorf("looked at %d manifests and read %d, want %d", rep.seen, d.gets, tc.reads)
				}
			}
		})
	}
}

// A run and a drill read one manifest for every run that made a copy they rely on, and a manifest
// is mostly refs. What they keep of one is the entries they asked about, and of those the refs only
// where they will be used.
func TestASearchKeepsOnlyTheRefsItWillUse(t *testing.T) {
	at := func(day int) *time.Time {
		at := time.Date(2026, 6, day, 9, 0, 0, 0, time.UTC)
		return &at
	}
	entry := func(slug string, day int, copiedAt *time.Time) RepoEntry {
		return RepoEntry{
			Slug: slug, Status: StatusSuccess, CopiedAt: copiedAt,
			Refs:      []RefEntry{{Name: "refs/heads/main", Commit: "c1"}},
			Artifacts: []ArtifactInfo{{Kind: "bundle", Key: fmt.Sprintf("github.com/%s/2026-06-%d/r.bundle", slug, day)}},
		}
	}
	skipped := entry("octo/a", 13, at(13))
	skipped.Status, skipped.Reason, skipped.Artifacts = StatusSkipped, ReasonUnchanged+" 2026-06-13", nil

	run := (&backupRun{date: "2026-06-15"}).entriesToKeep(map[string]bool{"octo/a": true})
	drill := newDrillCopies(DrillDeps{Dest: &stubDest{}}, "github.com/octo/manifests/x"+manifestSuffix,
		&Manifest{Repos: []RepoEntry{skipped, entry("octo/b", 15, at(15))}}, nil).search.keep

	for _, tc := range []struct {
		name       string
		keep       func(RepoEntry) (RepoEntry, bool)
		entry      RepoEntry
		kept, refs bool
	}{
		{"the run: a repository it does not cover", run, entry("octo/z", 13, at(13)), false, false},
		{"the run: an earlier copy", run, entry("octo/a", 13, at(13)), true, false},
		{"the run: a copy under its own date, which a rerun carries on", run, entry("octo/a", 15, at(15)), true, true},
		{"the run: a copy only its refs can date", run, entry("octo/a", 13, nil), true, true},
		{"the drill: the copy the drilled run relied on", drill, entry("octo/a", 13, at(13)), true, true},
		{"the drill: another copy of that repository", drill, entry("octo/a", 14, at(14)), true, false},
		{"the drill: a repository the drilled run copied itself", drill, entry("octo/b", 13, at(13)), false, false},
	} {
		got, kept := tc.keep(tc.entry)
		if kept != tc.kept || kept && (len(got.Refs) > 0) != tc.refs {
			t.Errorf("%s: kept %v with %d refs, want kept %v and its refs kept %v", tc.name, kept, len(got.Refs), tc.kept, tc.refs)
		}
		if kept && len(got.Artifacts) != 1 {
			t.Errorf("%s: its artifacts were dropped, and they say what the copy consists of", tc.name)
		}
	}

	// The refs of the copy are the ones the drilled manifest carries, so they are held once.
	if got, _ := drill(entry("octo/a", 13, at(13))); &got.Refs[0] != &skipped.Refs[0] {
		t.Error("the drill holds a second set of the refs the drilled manifest already has")
	}
}
