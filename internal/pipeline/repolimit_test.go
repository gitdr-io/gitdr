package pipeline_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gitdr.io/gitdr/internal/config"
	"gitdr.io/gitdr/internal/gitexec"
	"gitdr.io/gitdr/internal/pipeline"
	"gitdr.io/gitdr/internal/source"
)

const mib = 1 << 20

// noise is n bytes that no compression makes smaller.
func noise(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

// largeAndSmall is two repositories: octo/large, whose pack is over 3 MiB, and octo/small. They are
// cloned over file://, which sends a pack as a forge does. A bare path is copied file by file.
func largeAndSmall(t *testing.T) []source.Repo {
	t.Helper()
	isolateGit(t)
	large := initFixtureRepo(t)
	if err := os.WriteFile(filepath.Join(large, "noise.dat"), noise(t, 3*mib), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, large, "add", ".")
	gitIn(t, large, "commit", "-q", "-m", "a large file")
	return append(slugRepos("github.com", "file://"+large, "octo/large"),
		slugRepos("github.com", "file://"+initFixtureRepo(t), "octo/small")...)
}

// sizedRun backs up repos with a limit on the size of each, and returns the clones it started, by
// repository, beside what the run returned.
func sizedRun(t *testing.T, md *memDest, limit config.Size, at time.Time, repos []source.Repo) (*pipeline.BackupResult, map[string]int, error) {
	t.Helper()
	var logs bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	_, signer := drillKeys(t)
	cfg := recopyConfig()
	cfg.Backup.MaxRepoSize = limit
	cfg.Backup.Concurrency = 1 // one repository after the other, in the order given
	md.storeAt(at)
	res, err := pipeline.Backup(context.Background(), pipeline.BackupDeps{
		Config: cfg, Source: &fixtureSource{repos: repos}, Dest: md, Git: gitexec.New(log),
		SigningKey: signer, ToolVersion: "test", Now: func() time.Time { return at }, Logger: log,
	})
	clones := map[string]int{}
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var l struct {
			Msg  string
			Args []string
		}
		if json.Unmarshal([]byte(line), &l) == nil && l.Msg == "git" && slices.Contains(l.Args, "--mirror") {
			clones[strings.TrimSuffix(filepath.Base(l.Args[len(l.Args)-1]), ".git")]++
		}
	}
	return res, clones, err
}

// One repository over the limit fails by name, with its size and the limit, and leaves nothing under
// its date. The others are copied.
func TestARepositoryOverTheLimitFailsAlone(t *testing.T) {
	for _, tc := range []struct {
		name   string
		says   int64 // what the source says it takes, in KiB
		clones int
		want   []string
	}{
		{"the source says it is", 34 << 10, 0, []string{"the source says it takes 34.00MiB", "was not cloned"}},
		{"the source does not say", 0, 1, []string{"its clone was stopped at 1.00MiB"}},
		{"the source says it is not", 12, 1, []string{"its clone was stopped at 1.00MiB"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repos := largeAndSmall(t)
			repos[0].SizeKB = tc.says
			md := newMemDest(true)
			res, clones, err := sizedRun(t, md, mib, night(1), repos)
			if err == nil {
				t.Error("the run reported success")
			}
			large, small := entryFor(t, res, "octo/large"), entryFor(t, res, "octo/small")
			if large.Status != pipeline.StatusFailed || small.Status != pipeline.StatusSuccess {
				t.Fatalf("large is %s (%s) and small is %s (%s), want failed and success", large.Status, large.Error, small.Status, small.Error)
			}
			for _, want := range append(tc.want, "over backup.maxRepoSize (1MiB): ") {
				if !strings.Contains(large.Error, want) {
					t.Errorf("error %q, want it to say %q", large.Error, want)
				}
			}
			if strings.Contains(large.Error, "signal") || strings.Contains(large.Error, "exit status") {
				t.Errorf("error %q reads as a git that broke", large.Error)
			}
			if clones["large"] != tc.clones || clones["small"] != 1 {
				t.Errorf("clones = %v, want large cloned %d times and small once", clones, tc.clones)
			}
			if got := storedNames(md, "github.com/octo/large/"); len(got) != 0 {
				t.Errorf("stored %v for a repository that was not copied", got)
			}
		})
	}
}

// The kernel holds each file git writes to the limit, and a clone is more than its pack. This one has
// a pack under it, and a list of refs under it, and takes more than it with both.
func TestACloneIsMeasuredWhole(t *testing.T) {
	isolateGit(t)
	dir := initFixtureRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "noise.dat"), noise(t, 900<<10), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "-q", "-m", "900 KiB")
	const tags = 3000
	var refs bytes.Buffer
	for i := range tags {
		fmt.Fprintf(&refs, "create refs/tags/%060d HEAD\n", i)
	}
	cmd := exec.Command("git", "update-ref", "--stdin")
	cmd.Dir, cmd.Stdin = dir, &refs
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("tag it: %v: %s", err, out)
	}

	res, clones, err := sizedRun(t, newMemDest(true), mib, night(1), slugRepos("github.com", "file://"+dir, "octo/tagged"))
	e := entryFor(t, res, "octo/tagged")
	if err == nil || e.Status != pipeline.StatusFailed || !strings.Contains(e.Error, "over backup.maxRepoSize (1MiB): its clone takes 1.") {
		t.Errorf("%s: %s %s (%v), want it failed on what the clone takes", e.Slug, e.Status, e.Error, err)
	}
	if clones["tagged"] != 1 {
		t.Errorf("cloned %d times, want once", clones["tagged"])
	}
}

// A limit nothing reaches changes nothing, and neither does none.
func TestALimitThatIsNotReachedChangesNothing(t *testing.T) {
	repos := largeAndSmall(t)
	repos[0].SizeKB = 8 << 10
	var kept [][]string
	for _, limit := range []config.Size{0, 8 * mib} {
		md := newMemDest(true)
		res, _, err := sizedRun(t, md, limit, night(1), repos)
		if err != nil {
			t.Fatalf("limit %s: %v", limit, err)
		}
		if e := entryFor(t, res, "octo/large"); e.Status != pipeline.StatusSuccess {
			t.Errorf("limit %s: %s %s", limit, e.Status, e.Error)
		}
		kept = append(kept, storedNames(md, "github.com/"))
	}
	if !slices.Equal(kept[0], kept[1]) || !slices.Contains(kept[0], "large.bundle") {
		t.Errorf("stored %v without a limit and %v with one, want the same", kept[0], kept[1])
	}
}

// The limit is on what a run copies. A repository that has a good copy and has not moved since is
// still skipped, whatever its size.
func TestAnUnchangedRepositoryIsNotHeldToTheLimit(t *testing.T) {
	repos := largeAndSmall(t)
	repos[0].SizeKB = 34 << 10
	_, signer := drillKeys(t)
	md := newMemDest(true)
	if _, _, err := runLogged(md, recopyConfig(), signer, night(1), repos); err != nil {
		t.Fatal(err)
	}
	cfg := recopyConfig()
	cfg.Backup.MaxRepoSize = mib
	res, _, err := runLogged(md, cfg, signer, night(2), repos)
	if err != nil {
		t.Fatal(err)
	}
	if e := entryFor(t, res, "octo/large"); e.Status != pipeline.StatusSkipped {
		t.Errorf("large is %s (%s), want skipped", e.Status, e.Error)
	}
}

// What the pointers add up to is known before anything is fetched, and it counts with the git data.
func TestLFSObjectsOverTheLimitAreNotFetched(t *testing.T) {
	for _, tc := range []struct {
		name    string
		claimed int64
	}{
		{"on their own", 2 * mib},
		{"with the git data", mib - 90<<10}, // the fixture's own two objects take 87 KiB
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLFSRun(t)
			l.cfg.Backup.MaxRepoSize = mib
			l.pushes(t, "claims.bin", pointerTo(lfsObject{OID: objectOf([]byte("claims")).OID, Size: tc.claimed}))
			e, _, _, err := l.run(t, night(1))
			if err == nil || e.Status != pipeline.StatusFailed {
				t.Fatalf("%s = %s (%v), want failed", lfsSlug, e.Status, err)
			}
			for _, want := range []string{"over backup.maxRepoSize (1MiB): its clone takes 0.", "its LFS objects", "none of them was fetched"} {
				if !strings.Contains(e.Error, want) {
					t.Errorf("error %q, want it to say %q", e.Error, want)
				}
			}
			if asked := l.asked(); len(asked) != 0 {
				t.Errorf("the LFS server was asked for %v", asked)
			}
		})
	}

	t.Run("under it", func(t *testing.T) {
		l := newLFSRun(t)
		l.cfg.Backup.MaxRepoSize = mib
		if e, _, _, err := l.run(t, night(1)); err != nil || e.Status != pipeline.StatusSuccess {
			t.Errorf("%s = %s %s (%v), want success", lfsSlug, e.Status, e.Error, err)
		}
	})
}

// An object can be larger than its pointer says, and a server that goes by the id sends all of it.
// The fetch is stopped, git-lfs with it, whatever the server still has to send.
func TestAnObjectLargerThanItsPointerSaysIsStopped(t *testing.T) {
	l := newLFSRun(t)
	l.cfg.Backup.MaxRepoSize = 2 * mib
	made := objectOf([]byte("made up"))
	l.pushes(t, "small-it-says.bin", pointerTo(made))

	// 64 MiB, a MiB at a time over about 13 seconds.
	const pieces = 64
	var sent, open atomic.Int32
	l.server.sends(made.OID, func(w http.ResponseWriter, r *http.Request) {
		open.Add(1)
		defer open.Add(-1)
		piece := noise(t, mib)
		for range pieces {
			if _, err := w.Write(piece); err != nil || r.Context().Err() != nil {
				return
			}
			w.(http.Flusher).Flush()
			sent.Add(1)
			time.Sleep(200 * time.Millisecond)
		}
	})

	e, _, _, err := l.run(t, night(1))
	if err == nil || e.Status != pipeline.StatusFailed {
		t.Fatalf("%s = %s (%v), want failed", lfsSlug, e.Status, err)
	}
	for _, want := range []string{"over backup.maxRepoSize (2MiB): its clone takes 0.", "its LFS objects took", "before the fetch was stopped", "their pointers add up to 0.09MiB"} {
		if !strings.Contains(e.Error, want) {
			t.Errorf("error %q, want it to say %q", e.Error, want)
		}
	}
	// The connection is gone with git-lfs, not when the server has sent everything.
	for wait := time.Now().Add(3 * time.Second); open.Load() > 0 && time.Now().Before(wait); {
		time.Sleep(20 * time.Millisecond)
	}
	if open.Load() > 0 || sent.Load() > pieces/2 {
		t.Errorf("after the run ended the server had sent %d of %d MiB with %d downloads open, want the fetch stopped", sent.Load(), pieces, open.Load())
	}
}

// The archive and the bundle made from the clone are held to the limit too, both together.
func TestTheArchiveAndTheBundleCountToo(t *testing.T) {
	for _, tc := range []struct {
		name    string
		archive int64
		want    string
	}{
		{"the archive alone", mib + 1, "its LFS archive takes 1.01MiB"},
		{"the archive and the bundle", mib - 512, "its LFS archive takes 1.00MiB and its bundle was stopped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLFSRun(t)
			l.cfg.Backup.MaxRepoSize = mib
			defer pipeline.GrowLFSArchiveForTest(tc.archive)()
			e, _, _, err := l.run(t, night(1))
			if err == nil || e.Status != pipeline.StatusFailed {
				t.Fatalf("%s = %s (%v), want failed", lfsSlug, e.Status, err)
			}
			if want := "over backup.maxRepoSize (1MiB): " + tc.want; !strings.Contains(e.Error, want) {
				t.Errorf("error %q, want it to say %q", e.Error, want)
			}
			if got := storedNames(l.dest, "github.com/"+lfsSlug+"/"); len(got) != 0 {
				t.Errorf("stored %v for a repository that was not copied", got)
			}
		})
	}
}

// SPEC §6: a repository never holds more than twice the limit on the scratch disk. This one is close
// to the limit, half git data and half LFS objects, and is encrypted, which is when a copy takes the
// most.
func TestTheScratchDiskHoldsAtMostTwiceTheLimit(t *testing.T) {
	requireLFS(t)
	isolateGit(t)
	const limit = 8 * mib
	workdir, _ := initLFSFixture(t)
	for name, size := range map[string]int{"object.bin": 7 * mib / 2, "noise.dat": 7 * mib / 2} {
		if err := os.WriteFile(filepath.Join(workdir, name), noise(t, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, workdir, "add", ".")
	gitIn(t, workdir, "commit", "-q", "-m", "half and half")
	a := newAuthRun(t, workdir, filepath.Join(workdir, ".git", "lfs", "objects"), "lfsrepo", newToken(t))
	_, signer := drillKeys(t)
	cfg := testConfig()
	cfg.Source.Repo = lfsSlug
	cfg.Backup.MaxRepoSize = limit
	cfg.Encryption.Enabled = true
	cfg.Encryption.Key = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	scratch := t.TempDir()
	t.Setenv("TMPDIR", scratch)
	var most atomic.Int64
	done := make(chan struct{})
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		for {
			if n, err := gitexec.DiskUse(scratch); err == nil && n > most.Load() {
				most.Store(n)
			}
			select {
			case <-done:
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()
	res, err := pipeline.Backup(context.Background(), pipeline.BackupDeps{
		Config: cfg, Source: a.src, Dest: a.dest, Git: gitexec.New(nil), SigningKey: signer, ToolVersion: "test", Now: fixedClock(),
	})
	close(done)
	<-watched
	if err != nil {
		t.Fatalf("backup: %v (%+v)", err, res)
	}
	if got := most.Load(); got > 2*limit || got <= limit {
		t.Errorf("the scratch disk held %.1f MiB at the most, want over the limit of %d MiB, or this shows nothing, and at most twice it", float64(got)/mib, limit/mib)
	}
	if left, err := os.ReadDir(scratch); err != nil || len(left) != 0 {
		t.Errorf("left on the scratch disk: %v, %v", left, err)
	}
}
