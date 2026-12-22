package pipeline

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gitdr.io/gitdr/internal/gitexec"
	"gitdr.io/gitdr/internal/source"
)

// LFS objects the source does not have.
//
// A pointer can name an object its server never got. Anybody who can push can commit one, a forge
// can lose an object, and up to v0.1.27 every backup of such a repository then failed, every night
// and for good, which taught whoever read the failures to stop reading them.
//
// It is not a failure when the source itself says it does not have the object, because the copy then
// holds everything the source holds. That is said of the object, by its own code, and by the
// source's own LFS server; every other way an object can fail to arrive fails the repository as it
// did (missingAtSource). The entry names each one, so a restore can tell an object the source never
// had from one the backup lost, and says which copy still has one the source had once
// (findLastCopies).
//
// Refs do not move when an object reaches the source late. So a copy that lacks some is relied on
// as unchanged only after asking the source for them again (stillMissing).

// maxMissingLFS is the most missing objects an entry names, and past it the repository fails. Each
// takes up to about 135 bytes of a manifest, so this many are 13 MB of the 128 MiB that is read of
// one (maxManifestBytes). It leaves room for a repository moved to a forge without any of its LFS
// objects, and none for a push of a few million pointers to nothing, whose names would make a
// manifest no reader takes and so cost every other repository its copy. A variable, so a test can
// reach it (export_test.go).
var maxMissingLFS = 100_000

// maxLFSBytes is what the pointers of one repository can add up to. git-lfs shows how many bytes it
// has done, and crashes on 10^18 of them, in its fetch and in the checkout a restore does (3.8.1).
// No source holds half of that, so a repository past it has a pointer somebody made up.
const maxLFSBytes = 1 << 59

// claimedBytes is what the pointers add up to, and an error when that is more than git-lfs can
// count, by the one that claims the most.
func claimedBytes(needed []gitexec.LFSObject) (int64, error) {
	var total int64
	for _, o := range needed {
		if o.Size > maxLFSBytes-total {
			most := slices.MaxFunc(needed, func(a, b gitexec.LFSObject) int { return cmp.Compare(a.Size, b.Size) })
			return 0, fmt.Errorf("the repository's LFS pointers claim more bytes than git-lfs can count: the one to %s claims %d", most.OID, most.Size)
		}
		total += o.Size
	}
	return total, nil
}

// notFetched is the objects of needed that are not in the LFS store at objects, sorted by id.
//
// By id alone. git-lfs keeps an object only once its content has hashed to its id, and a pointer
// can give a real object a size it does not have.
func notFetched(objects string, needed []gitexec.LFSObject) []gitexec.LFSObject {
	var absent []gitexec.LFSObject
	for _, o := range needed {
		if _, err := os.Stat(filepath.Join(objects, o.OID[0:2], o.OID[2:4], o.OID)); err != nil {
			absent = append(absent, o)
		}
	}
	slices.SortFunc(absent, func(a, b gitexec.LFSObject) int { return cmp.Compare(a.OID, b.OID) })
	return absent
}

// missingAtSource returns absent, the objects a fetch ended without, when the source does not have
// any of them, and otherwise why they are not taken for that. ended is how the fetch ended, which
// said so of each.
//
// The source is asked once more before it is believed, for these objects alone, from a repository
// with nothing in it that whoever pushed could have named (gitexec.LFSAsk). Its own LFS server is the
// only one believed. A repository can name another, and what that one lacks may well be here.
func (r *backupRun) missingAtSource(ctx context.Context, cloneURL string, absent []gitexec.LFSObject, ended *gitexec.LFSFetchError) ([]MissingLFS, error) {
	if own := gitexec.LFSServer(cloneURL); ended.Server != own {
		return nil, fmt.Errorf("%d LFS objects are missing at %s, which is not the source's own LFS server (%s), and only that one is believed about an object it does not have: %w",
			len(absent), ended.Server, own, ended)
	}
	if len(absent) > maxMissingLFS {
		return nil, fmt.Errorf("%d LFS objects are missing at the source, more than the %d a manifest entry names: %w", len(absent), maxMissingLFS, ended)
	}
	missing := make([]MissingLFS, len(absent))
	for i, o := range absent {
		missing[i] = MissingLFS{OID: o.OID, Size: o.Size}
	}
	if err := r.askFor(ctx, cloneURL, missing); err != nil {
		return nil, fmt.Errorf("the source said it does not have %d LFS objects, and something else when asked again: %w", len(absent), err)
	}
	return missing, nil
}

// askFor asks the source for these objects, and returns nil when it does not have any of them.
func (r *backupRun) askFor(ctx context.Context, cloneURL string, missing []MissingLFS) error {
	auth, err := gitAuthHeader(ctx, r.src)
	if err != nil {
		return fmt.Errorf("source auth: %w", err)
	}
	objs := make([]gitexec.LFSObject, len(missing))
	for i, o := range missing {
		objs[i] = gitexec.LFSObject{OID: o.OID, Size: o.Size}
	}
	err = r.git.LFSAsk(ctx, cloneURL, objs, gitexec.Options{AuthHeader: auth, MaxLFSBytes: int64(r.cfg.Backup.MaxRepoSize)})
	var ended *gitexec.LFSFetchError
	switch {
	case err == nil:
		return errors.New("the source has them now")
	case errors.As(err, &ended) && ended.SaidMissing(objs):
		return nil
	}
	return err
}

// stillMissing reports whether the source still does not have any of the objects a copy lacks, which
// is what lets a run rely on that copy. A source that will not say has not said so, as with its refs
// (currentRefs), and the repository is copied: the copy fails if the source still will not answer.
func (r *backupRun) stillMissing(ctx context.Context, repo source.Repo, missing []MissingLFS) bool {
	if len(missing) == 0 || !r.cfg.Backup.LFS || !gitexec.LFSAvailable() {
		return true // nothing to ask for, or no way to copy it
	}
	cloneURL, err := r.src.CloneURL(ctx, repo)
	if err == nil {
		err = r.askFor(ctx, cloneURL, missing)
	}
	if err != nil {
		r.log.Info("the source did not say again that it lacks the LFS objects missing from an unchanged repository's copy; copying the repository again",
			"repo", repo.Slug(), "err", err)
		return false
	}
	return true
}

// findLastCopies gives each object of missing the copiedAt of the newest copy that has it, when the
// run knows of one. An object the source had and then lost is still in that copy, and nowhere else
// once the lock of that copy ends, so the record of it has to outlive the run that first missed it.
//
// It is worked out from manifests and not from an archive. What the last copy lacked itself keeps the
// copiedAt it had there, if it had one. Of the rest, the last copy has what the refs it was made from
// point at. The mirror still holds that history, unless it was rewritten since, and then nothing is
// claimed. Nothing is either when no manifest says whether the copy has an LFS archive.
func (r *backupRun) findLastCopies(ctx context.Context, repo source.Repo, mirror string, missing []MissingLFS) {
	prev, has := r.previous[repo.Slug()]
	if len(missing) == 0 || !has {
		return
	}
	if len(prev.artifacts) == 0 {
		dirs := copyDirs(r.manifestDir, repo.Host, repo.Owner)
		if made, _, err := r.copies.madeAt(ctx, dirs, repo.Slug(), prev.copiedAt, r.now()); err == nil && made != nil {
			prev.from(made.entry)
		}
	}
	lacked := byOID(prev.lfsMissing)
	at := map[string]*time.Time{}
	var could []gitexec.LFSObject
	for _, o := range missing {
		if then, ok := lacked[o.OID]; ok {
			at[o.OID] = then.CopiedAt
		} else {
			could = append(could, gitexec.LFSObject{OID: o.OID, Size: o.Size})
		}
	}
	if len(could) > 0 && hasLFSArchive(prev.artifacts) {
		commits := make([]string, 0, len(prev.refs))
		for _, oid := range prev.refs {
			commits = append(commits, oid)
		}
		named, err := r.git.LFSNamedIn(ctx, mirror, commits, could)
		if err != nil {
			r.log.Warn("could not tell whether the copy before this one has the missing LFS objects", "repo", repo.Slug(), "err", err)
		}
		copiedAt := prev.copiedAt.UTC()
		for _, o := range named {
			at[o.OID] = &copiedAt
		}
	}
	for i := range missing {
		missing[i].CopiedAt = at[missing[i].OID]
	}
}

// hasLFSArchive reports whether a copy that consists of these artifacts has one for its LFS objects.
func hasLFSArchive(artifacts []ArtifactInfo) bool {
	return slices.ContainsFunc(artifacts, func(a ArtifactInfo) bool { return a.Kind == "lfs" })
}

// byOID is objs by id, to look one up in.
func byOID(objs []MissingLFS) map[string]MissingLFS {
	ids := make(map[string]MissingLFS, len(objs))
	for _, o := range objs {
		ids[o.OID] = o
	}
	return ids
}

// The warnings about missing objects, one for a copy that was made and one for a copy relied on, and
// what either adds when an earlier copy has some of them.
const (
	copiedWithout   = "the source does not have some of the LFS objects this repository points at, so it is copied without them"
	reliedOnWithout = "the copy this run relies on lacks LFS objects, because the source did not have them"
	keepEarlier     = "; an earlier copy has some of them, so keep it until the source has them again"
)

// warnMissing says which repository lacks how many objects, and of those an earlier copy has, how
// many there are and which copy has the first of them. The manifest names every one.
func (r *backupRun) warnMissing(msg string, repo source.Repo, missing []MissingLFS) {
	if len(missing) == 0 {
		return
	}
	attrs := []any{"repo", repo.Slug(), "missing", len(missing), "first", missing[0].OID}
	var kept []MissingLFS
	for _, o := range missing {
		if o.CopiedAt != nil {
			kept = append(kept, o)
		}
	}
	if len(kept) > 0 {
		msg += keepEarlier
		attrs = append(attrs, "inEarlierCopies", len(kept), "firstOfThem", kept[0].OID, "inCopyOf", kept[0].CopiedAt.UTC().Format(time.RFC3339))
	}
	r.log.Warn(msg, attrs...)
}

// unexplainedPointers is the check of a restored tree: the files in it that are git-lfs pointers
// (lfsPointers) to anything but one of missing, the objects the source did not have, whose files are
// only counted.
func unexplainedPointers(ctx context.Context, root string, missing []MissingLFS) (rest []string, lacking int, err error) {
	pointers, err := lfsPointers(ctx, root)
	if err != nil || len(missing) == 0 {
		return pointers, 0, err
	}
	known := byOID(missing)
	for _, p := range pointers {
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(p)))
		if err != nil {
			return nil, 0, fmt.Errorf("read the restored tree back: %w", err)
		}
		if _, ok := known[pointerOID(string(b))]; ok {
			lacking++
		} else {
			rest = append(rest, p)
		}
	}
	return rest, lacking, nil
}

// pointerOID is the object a pointer file names, "" when it names none. git-lfs reads it from the
// first line with this key, and takes a file with another before it, other than an extension's, for
// no pointer at all.
func pointerOID(pointer string) string {
	for line := range strings.Lines(pointer) {
		if oid, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), "oid sha256:"); ok {
			return oid
		}
	}
	return ""
}

// lackingSummary is how a restore says that its copy lacks objects the source did not have: files is
// how many files of the checked-out tree are pointers because of it. "" when the copy lacks none.
func lackingSummary(objects, files int) string {
	switch {
	case objects == 0:
		return ""
	case files == 0:
		return fmt.Sprintf("%d LFS %s missing from this copy, because the source did not have %s when it was copied, and no file checked out needs %s",
			objects, plural(objects, "object is", "objects are"), plural(objects, "it", "them"), plural(objects, "it", "one"))
	}
	return fmt.Sprintf("%d %s, because the source did not have %s content when it was copied",
		files, plural(files, "file is still a git-lfs pointer", "files are still git-lfs pointers"), plural(files, "its", "their"))
}

// sourceLacked counts copies that lack LFS objects because the source did not have them, for a verify
// or a drill to say in one line.
type sourceLacked struct {
	objects, copies int
	first           string // the slug of the first of them
}

func (s *sourceLacked) add(slug string, objects int) {
	if objects == 0 {
		return
	}
	if s.copies++; s.copies == 1 {
		s.first = slug
	}
	s.objects += objects
}

// String is "" when no copy lacks any.
func (s *sourceLacked) String() string {
	switch s.copies {
	case 0:
		return ""
	case 1:
		return fmt.Sprintf("%d LFS %s missing from the copy of %s, because the source did not have %s when it was copied",
			s.objects, plural(s.objects, "object is", "objects are"), s.first, plural(s.objects, "it", "them"))
	}
	return fmt.Sprintf("%d LFS objects are missing from the copies of %d repositories, because the source did not have them when they were copied; the first is %s",
		s.objects, s.copies, s.first)
}
