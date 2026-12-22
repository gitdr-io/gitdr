package pipeline_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gitdr.io/gitdr/internal/config"
	"gitdr.io/gitdr/internal/crypto"
	"gitdr.io/gitdr/internal/dest"
	"gitdr.io/gitdr/internal/gitexec"
	"gitdr.io/gitdr/internal/pipeline"
)

// A git-lfs pointer can name an object its server never got. Anybody who can push can commit one,
// and up to v0.1.27 every backup of that repository then failed, every night.
//
// These run real git and git-lfs against a server whose answer for each object the test chooses.

// lfsObject is an LFS object as the manifest names one.
type lfsObject struct {
	OID  string
	Size int64
}

func objectOf(content []byte) lfsObject {
	sum := sha256.Sum256(content)
	return lfsObject{OID: hex.EncodeToString(sum[:]), Size: int64(len(content))}
}

// lfsEntry is a manifest entry as a consumer reads it: from the stored JSON, by field name.
type lfsEntry struct {
	Slug       string
	Status     string
	Error      string
	Reason     string
	Artifacts  []struct{ Kind, Key string }
	CopiedAt   *time.Time
	LFSMissing *[]struct {
		lfsObject
		CopiedAt *time.Time
	}
}

func (e lfsEntry) missing() []lfsObject {
	if e.LFSMissing == nil {
		return nil
	}
	out := make([]lfsObject, 0, len(*e.LFSMissing))
	for _, o := range *e.LFSMissing {
		out = append(out, o.lfsObject)
	}
	return out
}

// lastCopies is when the newest copy with each missing object was made, by id, nil where the entry
// names none.
func (e lfsEntry) lastCopies() map[string]*time.Time {
	out := map[string]*time.Time{}
	if e.LFSMissing != nil {
		for _, o := range *e.LFSMissing {
			out[o.OID] = o.CopiedAt
		}
	}
	return out
}

func sameTime(a, b *time.Time) bool {
	return a == nil && b == nil || a != nil && b != nil && a.Equal(*b)
}

// lfsRun is the backups of one repository, octo/lfsrepo, night after night.
type lfsRun struct {
	*authRun
	workdir string // where its commits are made
	store   string // the LFS objects its server has
	// big is the object of big.bin and second the one of second.bin, the repository's two.
	big, second lfsObject
	cfg         *config.Config
	pub         ed25519.PublicKey
	signer      ed25519.PrivateKey
}

const lfsSlug = "octo/lfsrepo"

func newLFSRun(t *testing.T) *lfsRun {
	t.Helper()
	requireLFS(t)
	isolateGit(t)
	workdir, contents := initTwoObjectLFSFixture(t)
	store := t.TempDir()
	if err := os.CopyFS(store, os.DirFS(filepath.Join(workdir, ".git", "lfs", "objects"))); err != nil {
		t.Fatal(err)
	}
	a := newAuthRun(t, workdir, store, "lfsrepo", newToken(t))
	// newAuthRun made a new HOME. One retry is enough here, where the default is eight with a
	// growing wait between them.
	for _, kv := range [][2]string{{"lfs.transfer.maxretries", "1"}, {"lfs.transfer.maxretrydelay", "1"}} {
		if out, err := exec.Command("git", "config", "--global", kv[0], kv[1]).CombinedOutput(); err != nil {
			t.Fatalf("git config %v: %v: %s", kv, err, out)
		}
	}
	pub, signer := drillKeys(t)
	cfg := testConfig()
	cfg.Source.Repo = lfsSlug
	return &lfsRun{authRun: a, workdir: workdir, store: store, big: objectOf(contents[0]), second: objectOf(contents[1]), cfg: cfg, pub: pub, signer: signer}
}

// loses takes an object away from the source's LFS server.
func (l *lfsRun) loses(t *testing.T, o lfsObject) {
	t.Helper()
	if err := os.Remove(l.server.objectPath(o.OID)); err != nil {
		t.Fatal(err)
	}
}

// gets puts it back.
func (l *lfsRun) gets(t *testing.T, o lfsObject) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(l.workdir, ".git", "lfs", "objects", o.OID[:2], o.OID[2:4], o.OID))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.server.objectPath(o.OID), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func (l *lfsRun) says(o lfsObject, answer int) {
	l.server.mu.Lock()
	defer l.server.mu.Unlock()
	if l.server.lfsSays == nil {
		l.server.lfsSays = map[string]int{}
	}
	l.server.lfsSays[o.OID] = answer
}

func (l *lfsRun) lfsServerSays(status int) {
	l.server.mu.Lock()
	defer l.server.mu.Unlock()
	l.server.lfsDown = status
}

// asked is the ids of the LFS batches the server has answered since the last call.
func (l *lfsRun) asked() [][]string {
	l.server.mu.Lock()
	defer l.server.mu.Unlock()
	out := l.server.lfsAsked
	l.server.lfsAsked = nil
	return out
}

// pushes commits files exactly as given, a name and a content at a time, past every filter, and
// pushes the commit.
func (l *lfsRun) pushes(t *testing.T, files ...string) {
	t.Helper()
	run := func(dir string, stdin string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	branch := run(l.workdir, "", "symbolic-ref", "HEAD")
	var commit strings.Builder
	fmt.Fprintf(&commit, "commit %s\ncommitter t <t@example.test> 1767225600 +0000\ndata 0\nfrom %s\n",
		branch, run(l.workdir, "", "rev-parse", "HEAD"))
	for f := range slices.Chunk(files, 2) {
		fmt.Fprintf(&commit, "M 100644 inline %s\ndata %d\n%s\n", f[0], len(f[1]), f[1])
	}
	run(l.workdir, commit.String(), "fast-import", "--quiet")
	run(l.bare, "", "fetch", "-q", l.workdir, "+refs/heads/*:refs/heads/*")
	run(l.bare, "", "update-server-info")
}

// pointerTo is a pointer file for o.
func pointerTo(o lfsObject) string {
	return fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", o.OID, o.Size)
}

// run is one backup at the given time, and returns the repository's entry in the manifest it
// stored, that manifest's key, the run's log, and its error.
func (l *lfsRun) run(t *testing.T, at time.Time) (lfsEntry, string, string, error) {
	t.Helper()
	return l.runInto(t, l.dest, at)
}

func (l *lfsRun) runInto(t *testing.T, d dest.Destination, at time.Time) (lfsEntry, string, string, error) {
	t.Helper()
	var logs bytes.Buffer
	// Debug, so every git command's arguments are in the log too.
	log := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	l.dest.storeAt(at)
	res, err := pipeline.Backup(ctx, pipeline.BackupDeps{
		Config: l.cfg, Source: l.src, Dest: d, Git: gitexec.New(log),
		SigningKey: l.signer, ToolVersion: "test", Now: func() time.Time { return at }, Logger: log,
	})
	if res == nil || res.ManifestKey == "" {
		t.Fatalf("no manifest: %v\n%s", err, logs.String())
	}
	stored, getErr := d.Get(ctx, res.ManifestKey)
	if getErr != nil {
		t.Fatal(getErr)
	}
	defer func() { _ = stored.Close() }()
	var doc struct{ Repos []lfsEntry }
	if err := json.NewDecoder(stored).Decode(&doc); err != nil || len(doc.Repos) != 1 {
		t.Fatalf("the manifest %s: %v, %d repositories", res.ManifestKey, err, len(doc.Repos))
	}
	return doc.Repos[0], res.ManifestKey, logs.String(), err
}

// everyRead counts what is read from the destination, every listing and every object.
type everyRead struct {
	*memDest
	lists, gets atomic.Int32
}

func (d *everyRead) List(ctx context.Context, prefix string) ([]dest.Object, error) {
	d.lists.Add(1)
	return d.memDest.List(ctx, prefix)
}

func (d *everyRead) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	d.gets.Add(1)
	return d.memDest.Get(ctx, key)
}

// missingWarnings is the warnings that say LFS objects are missing at the source, each as its fields.
func missingWarnings(t *testing.T, log string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(log), "\n") {
		var l map[string]any
		if err := json.Unmarshal([]byte(line), &l); err != nil {
			t.Fatalf("a log line that is not JSON: %q", line)
		}
		if l["level"] == "WARN" && l["repo"] == lfsSlug && l["missing"] != nil {
			out = append(out, l)
		}
	}
	return out
}

func (l *lfsRun) archiveKey(at time.Time) string {
	return "github.com/" + lfsSlug + "/" + at.Format("2006-01-02") + "/lfsrepo.lfs.tar"
}

// What the source says it does not have is not a failure of the backup: the copy holds everything
// the source holds, its entry names what the source lacked, and a warning says how many.
func TestAnObjectMissingAtTheSourceDoesNotFailTheRepository(t *testing.T) {
	for _, code := range []int{http.StatusNotFound, http.StatusGone} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			l := newLFSRun(t)
			l.loses(t, l.second)
			l.says(l.second, code)

			e, _, log, err := l.run(t, night(1))
			if err != nil || e.Status != pipeline.StatusSuccess {
				t.Fatalf("%s = %s %q (%v), want copied", lfsSlug, e.Status, e.Error, err)
			}
			if !slices.Equal(e.missing(), []lfsObject{l.second}) {
				t.Errorf("lfsMissing = %+v, want %+v", e.missing(), l.second)
			}
			if got, others := archivedLFS(t, l.dest, l.archiveKey(night(1))); !slices.Equal(got, []string{l.big.OID}) || len(others) != 0 {
				t.Errorf("the LFS archive holds %v and %v, want the object the source has", got, others)
			}
			w := missingWarnings(t, log)
			if len(w) != 1 || w[0]["missing"] != float64(1) || w[0]["first"] != l.second.OID {
				t.Errorf("warnings = %+v, want one that names %s and 1 object, %s", w, lfsSlug, l.second.OID)
			}
			// Once for everything, and once more about the one it said it does not have.
			if got := l.asked(); len(got) != 2 || len(got[0]) != 2 || !slices.Equal(got[1], []string{l.second.OID}) {
				t.Errorf("the LFS server was asked %v, want for both objects and then again for the missing one alone", got)
			}
		})
	}
}

// A source with none of the objects the refs point at. There is no LFS archive to store.
func TestASourceWithNoneOfTheObjects(t *testing.T) {
	l := newLFSRun(t)
	l.loses(t, l.big)
	l.loses(t, l.second)
	e, _, _, err := l.run(t, night(1))
	if err != nil || e.Status != pipeline.StatusSuccess {
		t.Fatalf("%s = %s %q (%v), want copied", lfsSlug, e.Status, e.Error, err)
	}
	want := []lfsObject{l.big, l.second}
	slices.SortFunc(want, func(a, b lfsObject) int { return strings.Compare(a.OID, b.OID) })
	if !slices.Equal(e.missing(), want) {
		t.Errorf("lfsMissing = %+v, want both, sorted by id: %+v", e.missing(), want)
	}
	for _, a := range e.Artifacts {
		if a.Kind == "lfs" {
			t.Errorf("an LFS archive was stored with nothing to put in it: %s", a.Key)
		}
	}
}

// A repository that fails after its LFS fetch has no copy, so its entry says nothing of what a copy
// lacks.
func TestAFailedEntryNamesNoMissingObjects(t *testing.T) {
	l := newLFSRun(t)
	l.loses(t, l.second)
	defer pipeline.FailLFSArchiveForTest(errors.New("no space left on device"))()
	e, _, _, err := l.run(t, night(1))
	if err == nil || e.Status != pipeline.StatusFailed || !strings.Contains(e.Error, "no space left") {
		t.Fatalf("%s = %s %q (%v), want failed on its LFS archive", lfsSlug, e.Status, e.Error, err)
	}
	if e.LFSMissing != nil {
		t.Errorf("the failed entry says a copy lacks %+v", e.missing())
	}
}

// A repository whose objects the source has says nothing about missing ones.
func TestNothingMissingLeavesTheFieldOut(t *testing.T) {
	l := newLFSRun(t)
	e, key, log, err := l.run(t, night(1))
	if err != nil || e.Status != pipeline.StatusSuccess {
		t.Fatalf("%s = %s %q (%v), want copied", lfsSlug, e.Status, e.Error, err)
	}
	if e.LFSMissing != nil || strings.Contains(string(l.dest.objs[key]), "lfsMissing") {
		t.Errorf("the entry has lfsMissing with nothing missing: %+v", e.missing())
	}
	if w := missingWarnings(t, log); len(w) != 0 {
		t.Errorf("warned about %+v", w)
	}
}

// Only the source's own word that it does not have an object is taken for that. Every other way an
// object can fail to arrive still fails the repository, with nothing stored, and so does an object
// that did not arrive with nobody saying why.
func TestEveryOtherLFSFailureStillFailsTheRepository(t *testing.T) {
	object := func(answer int) func(l *lfsRun) { return func(l *lfsRun) { l.says(l.second, answer) } }
	batch := func(status int) func(l *lfsRun) { return func(l *lfsRun) { l.lfsServerSays(status) } }
	for _, tc := range []struct {
		name string
		with func(l *lfsRun)
	}{
		{"the object is refused, 401", object(401)},
		{"the object is refused, 403", object(403)},
		{"the object has another size, 422", object(422)},
		{"too many requests, 429", object(429)},
		{"a server error for the object, 500", object(500)},
		{"a server error for the object, 503", object(503)},
		{"the bandwidth is spent, 509", object(509)},
		{"a code that only starts like one, 4040", object(4040)},
		{"neither a download nor an error", object(noWord)},
		{"the download is not found", object(downloadFails - 404)},
		{"the download is gone", object(downloadFails - 410)},
		{"the download fails", object(downloadFails - 500)},
		{"the batch is not found", batch(404)},
		{"the batch is gone", batch(410)},
		{"the batch is refused", batch(403)},
		{"the batch fails", batch(500)},
		{"the connection is cut", batch(noAnswer)},
		{"one object is missing and the other refused", func(l *lfsRun) { l.says(l.second, 404); l.says(l.big, 403) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLFSRun(t)
			tc.with(l)
			e, _, _, err := l.run(t, night(1))
			if err == nil || e.Status != pipeline.StatusFailed || !strings.HasPrefix(e.Error, "lfs fetch: ") {
				t.Errorf("%s = %s %q (%v), want failed on its LFS fetch", lfsSlug, e.Status, e.Error, err)
			}
			if e.LFSMissing != nil {
				t.Errorf("the failed entry says %+v is missing at the source", e.missing())
			}
			if got := storedNames(l.dest, "github.com/"+lfsSlug+"/"); len(got) != 0 {
				t.Errorf("stored %v for a repository whose LFS objects did not all arrive", got)
			}
		})
	}
}

// The source is believed the second time it says so, and it is asked the second time about nothing
// but the objects. What git-lfs prints of the first fetch can hold a name out of the repository.
func TestAnObjectIsMissingOnlyWhenTheSourceSaysSoTwice(t *testing.T) {
	l := newLFSRun(t)
	l.says(l.second, 404)
	l.server.mu.Lock()
	l.server.onLFSBatch = func(n int) {
		if n == 2 {
			l.server.lfsSays[l.second.OID] = 503
		}
	}
	l.server.mu.Unlock()
	e, _, _, err := l.run(t, night(1))
	if err == nil || e.Status != pipeline.StatusFailed {
		t.Fatalf("%s = %s %q (%v), want failed: the second answer was a server error", lfsSlug, e.Status, e.Error, err)
	}
	if len(l.asked()) < 2 {
		t.Error("the source was asked once")
	}
}

// A repository can name another LFS server in a file anybody who can push can change. That server
// is no word on what the source has: the objects may be at the source all along.
func TestAnotherLFSServerIsNotBelievedAboutAMissingObject(t *testing.T) {
	l := newLFSRun(t)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Objects []map[string]any `json:"objects"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		for _, o := range req.Objects {
			o["error"] = map[string]any{"code": 404, "message": "Object does not exist"}
		}
		w.Header().Set("Content-Type", "application/vnd.git-lfs+json")
		_ = json.NewEncoder(w).Encode(map[string]any{"transfer": "basic", "objects": req.Objects})
	}))
	t.Cleanup(other.Close)
	// With a password in its address, which git-lfs prints and nothing of gitdr's may.
	l.pushes(t, ".lfsconfig", "[lfs]\n\turl = "+strings.Replace(other.URL, "://", "://ann:hunter2@", 1)+"/elsewhere\n")

	e, _, log, err := l.run(t, night(1))
	if err == nil || e.Status != pipeline.StatusFailed || e.LFSMissing != nil {
		t.Fatalf("%s = %s, missing %+v (%v), want failed", lfsSlug, e.Status, e.missing(), err)
	}
	if !strings.Contains(e.Error, other.URL+"/elsewhere") || !strings.Contains(e.Error, "not the source's own") {
		t.Errorf("error %q does not say that %s is not the source's own LFS server", e.Error, other.URL)
	}
	if strings.Contains(e.Error, "hunter2") || strings.Contains(log, "hunter2") {
		t.Errorf("the password in the repository's .lfsconfig reached the manifest or the log: %s\n%s", e.Error, log)
	}
}

// A push can hold far more pointers to nothing than an error keeps the text of.
func TestHundredsOfObjectsMissing(t *testing.T) {
	l := newLFSRun(t)
	var files []string
	var want []lfsObject
	for i := range 700 {
		o := objectOf(fmt.Appendf(nil, "never pushed, %d", i))
		want = append(want, o)
		files = append(files, fmt.Sprintf("never/%d.bin", i), pointerTo(o))
	}
	slices.SortFunc(want, func(a, b lfsObject) int { return strings.Compare(a.OID, b.OID) })
	l.pushes(t, files...)
	e, _, log, err := l.run(t, night(1))
	if err != nil || e.Status != pipeline.StatusSuccess || !slices.Equal(e.missing(), want) {
		t.Fatalf("%s = %s %.300q, %d missing (%v), want copied with %d missing", lfsSlug, e.Status, e.Error, len(e.missing()), err, len(want))
	}
	if w := missingWarnings(t, log); len(w) != 1 || w[0]["missing"] != float64(len(want)) {
		t.Errorf("warnings = %+v, want one, for %d objects", w, len(want))
	}
	if got, _ := archivedLFS(t, l.dest, l.archiveKey(night(1))); len(got) != 2 {
		t.Errorf("the LFS archive holds %v, want the two objects the source has", got)
	}
}

// Past what an entry names the repository fails, and says why. Its manifest has to stay one that can
// be read.
func TestMoreObjectsMissingThanAnEntryNames(t *testing.T) {
	l := newLFSRun(t)
	defer pipeline.LimitMissingLFSForTest(1)()
	l.loses(t, l.second)
	if e, _, _, err := l.run(t, night(1)); err != nil || len(e.missing()) != 1 {
		t.Fatalf("at the limit: %s %q (%v), want copied with 1 missing", e.Status, e.Error, err)
	}
	l.loses(t, l.big)
	l.pushes(t, "note.txt", "another commit")
	e, _, _, err := l.run(t, night(2))
	if err == nil || e.Status != pipeline.StatusFailed || e.LFSMissing != nil {
		t.Fatalf("past the limit: %s, missing %+v (%v), want failed", e.Status, e.missing(), err)
	}
	if want := "2 LFS objects are missing at the source, more than the 1 a manifest entry names"; !strings.Contains(e.Error, want) {
		t.Errorf("error %q, want it to say %q", e.Error, want)
	}
}

// git-lfs crashes on a pointer that claims 10^18 bytes, in the fetch and in the checkout a restore
// does. The repository fails, and what it says names the pointer rather than where git-lfs crashed.
func TestAPointerThatClaimsMoreThanGitLFSCounts(t *testing.T) {
	made := lfsObject{OID: objectOf([]byte("made up")).OID, Size: 1 << 62}
	l := newLFSRun(t)
	l.pushes(t, "made-up.bin", pointerTo(made))
	e, _, _, err := l.run(t, night(1))
	if err == nil || e.Status != pipeline.StatusFailed {
		t.Fatalf("%s = %s (%v), want failed", lfsSlug, e.Status, err)
	}
	if want := fmt.Sprintf("claim more bytes than git-lfs can count: the one to %s claims %d", made.OID, made.Size); !strings.Contains(e.Error, want) || strings.Contains(e.Error, "goroutine") {
		t.Errorf("error %q, want it to say %q", e.Error, want)
	}
}

// An LFS object can reach the source after the commit that points at it, and no ref moves then. So
// a run does not rely on a copy that lacks one until it has asked the source for it, and for it
// alone.
func TestAnObjectTheSourceGetsLaterIsCopied(t *testing.T) {
	l := newLFSRun(t)
	l.loses(t, l.second)
	first, _, _, err := l.run(t, night(1))
	if err != nil {
		t.Fatalf("night 1: %v", err)
	}
	l.asked()

	e, _, log, err := l.run(t, night(2))
	if err != nil || e.Status != pipeline.StatusSkipped || !strings.HasPrefix(e.Reason, pipeline.ReasonUnchanged) {
		t.Fatalf("night 2 = %s %q %q (%v), want skipped as unchanged", e.Status, e.Reason, e.Error, err)
	}
	if !slices.Equal(e.missing(), []lfsObject{l.second}) || e.CopiedAt == nil || !e.CopiedAt.Equal(*first.CopiedAt) {
		t.Errorf("night 2 relies on a copy made at %v that lacks %+v, want the first night's and %+v", e.CopiedAt, e.missing(), l.second)
	}
	if w := missingWarnings(t, log); len(w) != 1 || w[0]["missing"] != float64(1) {
		t.Errorf("night 2 warnings = %+v, want one for 1 object", w)
	}
	if got := l.asked(); len(got) != 1 || !slices.Equal(got[0], []string{l.second.OID}) {
		t.Errorf("night 2 asked the LFS server for %v, want the missing object alone", got)
	}

	l.gets(t, l.second)
	e, _, log, err = l.run(t, night(3))
	if err != nil || e.Status != pipeline.StatusSuccess || e.LFSMissing != nil {
		t.Fatalf("night 3 = %s %q %q, missing %+v (%v), want a copy with nothing missing", e.Status, e.Reason, e.Error, e.missing(), err)
	}
	if got, _ := archivedLFS(t, l.dest, l.archiveKey(night(3))); len(got) != 2 {
		t.Errorf("night 3's archive holds %v, want both objects", got)
	}
	if w := missingWarnings(t, log); len(w) != 0 {
		t.Errorf("night 3 warned about %+v", w)
	}

	l.asked()
	e, _, _, err = l.run(t, night(4))
	if err != nil || e.Status != pipeline.StatusSkipped || e.LFSMissing != nil {
		t.Fatalf("night 4 = %s, missing %+v (%v), want skipped", e.Status, e.missing(), err)
	}
	if got := l.asked(); len(got) != 0 {
		t.Errorf("night 4 asked the LFS server for %v, want nothing: the copy lacks nothing", got)
	}
}

// A source that will not answer has not said the object is still missing. The repository is copied
// as if its refs had moved, and fails if the source still will not answer.
func TestASourceThatWillNotSayIsNotReliedOn(t *testing.T) {
	l := newLFSRun(t)
	l.loses(t, l.second)
	if _, _, _, err := l.run(t, night(1)); err != nil {
		t.Fatalf("night 1: %v", err)
	}
	l.lfsServerSays(http.StatusInternalServerError)
	if e, _, _, err := l.run(t, night(2)); err == nil || e.Status != pipeline.StatusFailed {
		t.Errorf("night 2 = %s %q (%v), want failed", e.Status, e.Reason, err)
	}
	l.lfsServerSays(0)
	if e, _, _, err := l.run(t, night(3)); err != nil || e.Status != pipeline.StatusSkipped || len(e.missing()) != 1 {
		t.Errorf("night 3 = %s, missing %+v (%v), want skipped, on the copy of night 1", e.Status, e.missing(), err)
	}
}

// With LFS turned off a run has no way to copy the object, and nothing to ask.
func TestARunWithoutLFSDoesNotAskForTheMissing(t *testing.T) {
	l := newLFSRun(t)
	l.loses(t, l.second)
	if _, _, _, err := l.run(t, night(1)); err != nil {
		t.Fatalf("night 1: %v", err)
	}
	l.asked()
	l.cfg.Backup.LFS = false
	e, _, _, err := l.run(t, night(2))
	if err != nil || e.Status != pipeline.StatusSkipped || len(e.missing()) != 1 {
		t.Errorf("night 2 = %s, missing %+v (%v), want skipped, still saying what the copy lacks", e.Status, e.missing(), err)
	}
	if got := l.asked(); len(got) != 0 {
		t.Errorf("asked the LFS server for %v with backup.lfs off", got)
	}
}

// A same-day rerun relies on the copy made earlier that day, and says what it lacks.
func TestASameDayRerunSaysWhatTheCopyLacks(t *testing.T) {
	l := newLFSRun(t)
	l.loses(t, l.second)
	if _, _, _, err := l.run(t, night(1)); err != nil {
		t.Fatalf("night 1: %v", err)
	}
	e, _, log, err := l.run(t, night(1).Add(2*time.Hour))
	if err != nil || e.Status != pipeline.StatusSkipped || e.Reason != pipeline.ReasonResume {
		t.Fatalf("rerun = %s %q %q (%v), want skipped as already backed up", e.Status, e.Reason, e.Error, err)
	}
	if !slices.Equal(e.missing(), []lfsObject{l.second}) {
		t.Errorf("rerun lfsMissing = %+v, want %+v", e.missing(), l.second)
	}
	if w := missingWarnings(t, log); len(w) != 1 {
		t.Errorf("rerun warnings = %+v, want one", w)
	}
}

// An object the source had and then lost is still in an earlier copy. The entry says which, in every
// run from the one that first missed it, and the warning says to keep that copy. A pointer that came
// since, to an object nobody ever had, is not one of those.
func TestTheManifestSaysWhichCopyStillHasALostObject(t *testing.T) {
	never := objectOf([]byte("an object that was never pushed"))
	at := night
	// loses takes the second object away and pushes the pointer to nothing.
	loses := func(t *testing.T, l *lfsRun) {
		t.Helper()
		l.loses(t, l.second)
		l.pushes(t, "never.bin", pointerTo(never))
	}
	night := func(t *testing.T, l *lfsRun, n int, status string) (lfsEntry, []map[string]any) {
		t.Helper()
		e, _, log, err := l.run(t, at(n))
		if err != nil || e.Status != status {
			t.Fatalf("night %d = %s %q %q (%v), want %s", n, e.Status, e.Reason, e.Error, err, status)
		}
		return e, missingWarnings(t, log)
	}
	// says holds an entry and its warning to the copy that has the second object, nil for none.
	says := func(t *testing.T, l *lfsRun, n int, e lfsEntry, w []map[string]any, in *time.Time) {
		t.Helper()
		if got := e.lastCopies(); len(got) != 2 || got[never.OID] != nil || !sameTime(got[l.second.OID], in) {
			t.Errorf("night %d names %v, want %s with no copy and %s in the copy of %v", n, got, never.OID, l.second.OID, in)
		}
		if len(w) != 1 || w[0]["missing"] != float64(2) {
			t.Fatalf("night %d warnings = %+v, want one for 2 objects", n, w)
		}
		msg, _ := w[0]["msg"].(string)
		if in == nil {
			if w[0]["inCopyOf"] != nil || w[0]["inEarlierCopies"] != nil || strings.Contains(msg, "keep") {
				t.Errorf("night %d warning = %+v, for an object no copy has", n, w[0])
			}
			return
		}
		if w[0]["inEarlierCopies"] != float64(1) || w[0]["firstOfThem"] != l.second.OID || w[0]["inCopyOf"] != in.Format(time.RFC3339) || !strings.Contains(msg, "keep it") {
			t.Errorf("night %d warning = %+v, want it to say to keep the copy of %v for %s", n, w[0], in, l.second.OID)
		}
	}

	t.Run("from the first night on", func(t *testing.T) {
		l := newLFSRun(t)
		first, _ := night(t, l, 1, pipeline.StatusSuccess)
		loses(t, l)
		e, w := night(t, l, 2, pipeline.StatusSuccess)
		says(t, l, 2, e, w, first.CopiedAt)
		l.pushes(t, "note.txt", "a commit, so the next copy is made from one that lacks it too")
		e, w = night(t, l, 3, pipeline.StatusSuccess)
		says(t, l, 3, e, w, first.CopiedAt)
		e, w = night(t, l, 4, pipeline.StatusSkipped)
		says(t, l, 4, e, w, first.CopiedAt)
		l.pushes(t, "note.txt", "and a copy after a skip")
		e, w = night(t, l, 5, pipeline.StatusSuccess)
		says(t, l, 5, e, w, first.CopiedAt)
	})

	t.Run("a copy some nights before, with skips since", func(t *testing.T) {
		l := newLFSRun(t)
		first, _ := night(t, l, 1, pipeline.StatusSuccess)
		night(t, l, 2, pipeline.StatusSkipped)
		night(t, l, 3, pipeline.StatusSkipped)
		loses(t, l)
		e, w := night(t, l, 4, pipeline.StatusSuccess)
		says(t, l, 4, e, w, first.CopiedAt)
	})

	t.Run("the newest of the copies that have it", func(t *testing.T) {
		l := newLFSRun(t)
		night(t, l, 1, pipeline.StatusSuccess)
		loses(t, l)
		night(t, l, 2, pipeline.StatusSuccess)
		l.gets(t, l.second)
		again, _ := night(t, l, 3, pipeline.StatusSuccess)
		if got := again.missing(); !slices.Equal(got, []lfsObject{never}) {
			t.Fatalf("night 3 names %v, want %s alone: the source has the other again", got, never.OID)
		}
		l.loses(t, l.second)
		l.pushes(t, "note.txt", "another commit")
		e, w := night(t, l, 4, pipeline.StatusSuccess)
		says(t, l, 4, e, w, again.CopiedAt)
	})

	t.Run("a copy made without LFS has none", func(t *testing.T) {
		l := newLFSRun(t)
		l.cfg.Backup.LFS = false
		night(t, l, 1, pipeline.StatusSuccess)
		l.cfg.Backup.LFS = true
		loses(t, l)
		e, w := night(t, l, 2, pipeline.StatusSuccess)
		says(t, l, 2, e, w, nil)
	})

	t.Run("nothing more is read from the bucket for it", func(t *testing.T) {
		reads := func(lose bool) (lists, gets int) {
			l := newLFSRun(t)
			night(t, l, 1, pipeline.StatusSuccess)
			if lose {
				loses(t, l)
			} else {
				l.pushes(t, "note.txt", "another commit")
			}
			d := &everyRead{memDest: l.dest}
			if _, _, _, err := l.runInto(t, d, at(2)); err != nil {
				t.Fatal(err)
			}
			return int(d.lists.Load()), int(d.gets.Load())
		}
		wantLists, wantGets := reads(false)
		if lists, gets := reads(true); lists != wantLists || gets != wantGets {
			t.Errorf("%d listings and %d reads, want the %d and %d of a run with nothing missing", lists, gets, wantLists, wantGets)
		}
	})
}

// An engine up to v0.1.27 skips on a copy a later one made and leaves out what that copy lacks,
// because it does not know the field. The next run takes it from the run that made the copy: it asks
// the source again, and says what is missing.
func TestASkipByAnOlderEngineDoesNotLoseWhatTheCopyLacks(t *testing.T) {
	l := newLFSRun(t)
	first, _, _, err := l.run(t, night(1))
	if err != nil {
		t.Fatal(err)
	}
	l.loses(t, l.second)
	l.pushes(t, "note.txt", "another commit")
	if _, _, _, err := l.run(t, night(2)); err != nil {
		t.Fatal(err)
	}
	_, key, _, err := l.run(t, night(3))
	if err != nil {
		t.Fatal(err)
	}
	l.forgetMissing(t, key, l.second)
	l.asked()

	e, _, log, err := l.run(t, night(4))
	if err != nil || e.Status != pipeline.StatusSkipped {
		t.Fatalf("night 4 = %s %q (%v), want skipped", e.Status, e.Error, err)
	}
	if !slices.Equal(e.missing(), []lfsObject{l.second}) || !sameTime(e.lastCopies()[l.second.OID], first.CopiedAt) {
		t.Errorf("night 4 names %v, want %s in the copy of %v", e.lastCopies(), l.second.OID, first.CopiedAt)
	}
	if w := missingWarnings(t, log); len(w) != 1 {
		t.Errorf("night 4 warnings = %+v, want one", w)
	}
	if got := l.asked(); len(got) != 1 || !slices.Equal(got[0], []string{l.second.OID}) {
		t.Errorf("night 4 asked the LFS server for %v, want the missing object alone", got)
	}

	l.gets(t, l.second)
	if e, _, _, err := l.run(t, night(5)); err != nil || e.Status != pipeline.StatusSuccess || e.LFSMissing != nil {
		t.Errorf("night 5 = %s, missing %v (%v), want a copy with nothing missing", e.Status, e.missing(), err)
	}
}

// verify, restore and drill read what the source lacked from the signed manifest. They say it, and
// they do not fail over it.
func TestVerifyRestoreAndDrillKnowWhatTheSourceLacked(t *testing.T) {
	l := newLFSRun(t)
	t.Chdir(t.TempDir())
	l.loses(t, l.second)
	_, key, _, err := l.run(t, night(1))
	if err != nil {
		t.Fatal(err)
	}
	_, skipKey, _, err := l.run(t, night(2))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	for _, k := range []string{key, skipKey} {
		if res, err := pipeline.Verify(ctx, pipeline.VerifyDeps{Dest: l.dest, PublicKey: l.pub}, k); err != nil || len(res.Failures) != 0 {
			t.Errorf("verify %s: %v %v", k, err, res.Failures)
		}
	}

	out := filepath.Join(t.TempDir(), "restored")
	res, err := pipeline.Restore(ctx, pipeline.RestoreDeps{Dest: l.dest, Git: gitexec.New(nil), PublicKey: l.pub},
		pipeline.RestoreRequest{ManifestKey: key, Owner: "octo", Name: "lfsrepo", OutDir: out})
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if want := "1 file is still a git-lfs pointer, because the source did not have its content when it was copied"; !strings.Contains(res.Verification, want) {
		t.Errorf("Verification = %q\nwant it to say %q", res.Verification, want)
	}
	if b, _ := json.Marshal(res); !strings.Contains(string(b), `"verified":true,"lfsObjectsMissing":1}`) {
		t.Errorf("restore --output json = %s, want it to say 1 object is missing", b)
	}
	if b, err := os.ReadFile(filepath.Join(out, "big.bin")); err != nil || objectOf(b) != l.big {
		t.Errorf("big.bin did not come back: %v, %d bytes", err, len(b))
	}
	if b, err := os.ReadFile(filepath.Join(out, "second.bin")); err != nil || string(b) != pointerTo(l.second) {
		t.Errorf("second.bin = %q (%v), want its pointer", b, err)
	}

	// With and without a key: a drill has the manifest either way.
	for _, pub := range []ed25519.PublicKey{l.pub, nil} {
		for _, k := range []string{key, skipKey} {
			doc, err := drillManifest(t, l.dest, pub, k, 0)
			if err != nil || doc.repo(t, lfsSlug).Status != pipeline.StatusSuccess {
				t.Errorf("drill of %s, public key %v: %v, %s", k, pub != nil, err, doc.repo(t, lfsSlug).Error)
				continue
			}
			if n := doc.repo(t, lfsSlug).LFSObjectsMissing; n == nil || *n != 1 {
				t.Errorf("drill of %s: lfsObjectsMissing = %v, want 1", k, n)
			}
		}
	}

	// Without a key a restore has read no manifest, so nothing tells it the source lacked the
	// object. It fails as it always did, and the log says what would.
	var logs bytes.Buffer
	_, err = pipeline.Restore(ctx, pipeline.RestoreDeps{Dest: l.dest, Git: gitexec.New(nil), Logger: slog.New(slog.NewJSONHandler(&logs, nil))},
		pipeline.RestoreRequest{Host: "github.com", Owner: "octo", Name: "lfsrepo", Date: night(1).Format("2006-01-02"), OutDir: filepath.Join(t.TempDir(), "r")})
	if err == nil || err.Error() != `lfs restore incomplete: 1 file(s) are still pointers, first is "second.bin"` {
		t.Errorf("restore without a key: %v\nwant it to fail on second.bin", err)
	}
	if !strings.Contains(logs.String(), "set manifest.publicKeyPath and it accepts") {
		t.Errorf("the log does not say what a restore with the key does:\n%s", logs.String())
	}
}

// What restore --output json says of it: how many objects the copy lacks when it read the manifest, 0
// when that names none, and nothing at all without a key, when it read none.
func TestRestoreSaysHowManyObjectsItsCopyLacks(t *testing.T) {
	l := newLFSRun(t)
	t.Chdir(t.TempDir())
	if _, _, _, err := l.run(t, night(1)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		pub  ed25519.PublicKey
		want string
	}{{l.pub, `"verified":true,"lfsObjectsMissing":0}`}, {nil, `"verified":true}`}} {
		res, err := pipeline.Restore(context.Background(), pipeline.RestoreDeps{Dest: l.dest, Git: gitexec.New(nil), PublicKey: tc.pub},
			pipeline.RestoreRequest{Host: "github.com", Owner: "octo", Name: "lfsrepo", Date: night(1).Format("2006-01-02"), OutDir: filepath.Join(t.TempDir(), "r")})
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := json.Marshal(res); !strings.HasSuffix(string(b), tc.want) {
			t.Errorf("with a key %v: %s, want it to end %s", tc.pub != nil, b, tc.want)
		}
	}
}

// With every object missing there is no archive, and the restore is judged by the same list.
func TestARestoreWithNoArchiveGoesByTheSameList(t *testing.T) {
	l := newLFSRun(t)
	t.Chdir(t.TempDir())
	l.loses(t, l.big)
	l.loses(t, l.second)
	_, key, _, err := l.run(t, night(1))
	if err != nil {
		t.Fatal(err)
	}
	restore := func(key string) (*pipeline.RestoreResult, error) {
		return pipeline.Restore(context.Background(), pipeline.RestoreDeps{Dest: l.dest, Git: gitexec.New(nil), PublicKey: l.pub},
			pipeline.RestoreRequest{ManifestKey: key, Owner: "octo", Name: "lfsrepo", OutDir: filepath.Join(t.TempDir(), "r")})
	}
	res, err := restore(key)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if want := "2 files are still git-lfs pointers, because the source did not have their content when it was copied"; !strings.Contains(res.Verification, want) {
		t.Errorf("Verification = %q\nwant it to say %q", res.Verification, want)
	}
	l.forgetMissing(t, key, l.second)
	if _, err := restore(key); err == nil || !strings.Contains(err.Error(), `1 file(s) came back as git-lfs pointers, first is "second.bin"`) {
		t.Errorf("restore = %v, want it to fail on second.bin alone, which the manifest does not name", err)
	}
}

// Any other missing object fails, whatever else the manifest says the source lacked.
func TestAMissingObjectTheManifestDoesNotNameStillFails(t *testing.T) {
	l := newLFSRun(t)
	t.Chdir(t.TempDir())
	never := objectOf([]byte("an object that was never pushed"))
	l.pushes(t, "never.bin", pointerTo(never))
	l.loses(t, l.second)
	e, key, _, err := l.run(t, night(1))
	if err != nil || len(e.missing()) != 2 {
		t.Fatalf("night 1: %v, missing %+v", err, e.missing())
	}
	l.forgetMissing(t, key, l.second)

	const want = `lfs restore incomplete: 1 file(s) are still pointers, first is "second.bin"`
	_, err = pipeline.Restore(context.Background(), pipeline.RestoreDeps{Dest: l.dest, Git: gitexec.New(nil), PublicKey: l.pub},
		pipeline.RestoreRequest{ManifestKey: key, Owner: "octo", Name: "lfsrepo", OutDir: filepath.Join(t.TempDir(), "r")})
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("restore = %v, want %q", err, want)
	}
	for _, pub := range []ed25519.PublicKey{l.pub, nil} {
		doc, err := drillManifest(t, l.dest, pub, key, 0)
		if !errors.Is(err, pipeline.ErrDrillFailures) || !strings.Contains(doc.repo(t, lfsSlug).Error, want) {
			t.Errorf("drill, public key %v: %v, %q, want %q", pub != nil, err, doc.repo(t, lfsSlug).Error, want)
		}
	}
}

// forgetMissing takes o out of the entry's lfsMissing in the manifest at key, and the field with it
// when nothing is left, and signs it again.
func (l *lfsRun) forgetMissing(t *testing.T, key string, o lfsObject) {
	t.Helper()
	l.dest.mu.Lock()
	defer l.dest.mu.Unlock()
	var m map[string]any
	if err := json.Unmarshal(l.dest.objs[key], &m); err != nil {
		t.Fatal(err)
	}
	repo := m["repos"].([]any)[0].(map[string]any)
	named, _ := repo["lfsMissing"].([]any)
	repo["lfsMissing"] = slices.DeleteFunc(slices.Clone(named), func(v any) bool { return v.(map[string]any)["oid"] == o.OID })
	if left := repo["lfsMissing"].([]any); len(left) != len(named)-1 {
		t.Fatalf("lfsMissing named %+v, and %s was to be taken out of it", named, o.OID)
	}
	if len(named) == 1 {
		delete(repo, "lfsMissing")
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	l.dest.objs[key] = b
	l.dest.objs[key+".sig"] = []byte(base64.StdEncoding.EncodeToString(crypto.Sign(l.signer, b)))
}
