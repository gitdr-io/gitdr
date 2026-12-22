package pipeline

import (
	"context"
	"path"
	"slices"
	"strings"
	"sync"

	"gitdr.io/gitdr/internal/source"
)

// Asking the store for a copy before a skip relies on it.
//
// A skip writes nothing and reports the repository as protected, so it is worth what the copy it
// relies on is worth. The refs say that nothing changed and copiedAt that the copy is young enough.
// Neither says that it is still there. A lifecycle rule, a person with delete rights or a lock that
// was never set can take it away, and up to v0.1.27 every run then skipped the repository and exited
// 0, for up to thirty days, with nothing stored for it.
//
// The store gives one of three answers, as everywhere else in this tool:
//
//	there      the listing has every artifact the copy's manifest records: the skip stands
//	not there  it lacks one, or no manifest records the copy: the repository is copied again
//	no answer  the store would not list it: the skip stands, and the run says so once
//
// Every artifact, and not the bundle alone. A restore needs the bundle, its checksum and the LFS
// archive when there is one. The metadata is what the forge said that night, which it cannot say
// again. verify, a same-day rerun and a drill hold a copy to the same list, and one listing of the
// folder answers for all of it, so nothing less would be cheaper.
//
// What the objects hold is not looked at. That takes reading them, which is verify's and the
// drill's work.

// uncheckedCopies is the skips of a run whose copy the store would not show, for the one warning
// the run gives about all of them.
type uncheckedCopies struct {
	mu    sync.Mutex
	count int
	first error // why, for the first of them
}

func (u *uncheckedCopies) add(err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.count++; u.first == nil {
		u.first = err
	}
}

// missingFromCopy asks the store for the copy of repo that prev describes, and returns what is
// missing of it: the key of an artifact that is not stored, or what else it lacks, and "" when it is
// all there. An error means the store would not say.
//
// It costs one listing. What the copy consists of comes from the manifest of the run that made it,
// which is the one that decided the skip or an earlier one, read once for all the repositories that
// rely on it. When it is an earlier one, prev is completed from it.
func (r *backupRun) missingFromCopy(ctx context.Context, repo source.Repo, prev *previousCopy) (string, error) {
	if len(prev.artifacts) == 0 {
		dirs := copyDirs(r.manifestDir, repo.Host, repo.Owner)
		made, rep, err := r.copies.madeAt(ctx, dirs, repo.Slug(), prev.copiedAt, r.now())
		switch {
		case err != nil:
			return "", err
		case made != nil:
			prev.from(made.entry)
		case rep.unread != nil:
			return "", rep.unread
		default:
			// Without it nothing can restore the copy with the key, and no drill can pass it.
			return "a manifest that records it, under " + strings.Join(dirs, "/, ") + "/", nil
		}
	}
	artifacts := prev.artifacts
	bundle := slices.IndexFunc(artifacts, func(a ArtifactInfo) bool { return a.Kind == "bundle" })
	if bundle < 0 {
		return "a bundle, since its manifest records none", nil
	}
	objs, err := r.dst.List(ctx, path.Dir(artifacts[bundle].Key)+"/")
	if err != nil {
		return "", err
	}
	stored := make(map[string]bool, len(objs))
	for _, o := range objs {
		stored[o.Key] = true
	}
	for _, a := range artifacts {
		if !stored[a.Key] {
			return a.Key, nil
		}
	}
	return "", nil
}

// warnUnchecked says, once for the whole run, that the store would not show the copies some skips
// rely on, and what would let it.
func (r *backupRun) warnUnchecked() {
	r.unchecked.mu.Lock()
	defer r.unchecked.mu.Unlock()
	if r.unchecked.count == 0 {
		return
	}
	r.log.Warn("could not check that the copies of unchanged repositories are still stored, because the destination would not say. "+
		"The repositories were skipped all the same, and one whose copy is gone has no backup until its refresh. "+
		"If the destination refused, allow the backup's credential to list the whole bucket",
		"count", r.unchecked.count, "permission", listPermission(r.cfg.Destination.Type), "err", r.unchecked.first)
}

// listPermission is what each kind of store calls the permission to list a bucket.
func listPermission(destination string) string {
	switch destination {
	case "gcs":
		return "storage.objects.list on the bucket"
	case "azure":
		return "the role Storage Blob Data Reader on the container, or List on a SAS"
	default:
		return "s3:ListBucket on the bucket, or listFiles on a Backblaze B2 key"
	}
}

// entriesToKeep is what the run keeps of the manifests it searches: the entries of the repositories
// it covers. Their refs are dropped but for a copy filed under this run's date, whose refs a
// same-day rerun carries on (resumed). They are most of a manifest, and a run can read one for
// every day a copy it relies on was made.
func (r *backupRun) entriesToKeep(selected map[string]bool) func(RepoEntry) (RepoEntry, bool) {
	return func(e RepoEntry) (RepoEntry, bool) {
		if !selected[e.Slug] {
			return e, false
		}
		if slices.ContainsFunc(e.Artifacts, func(a ArtifactInfo) bool { return path.Base(path.Dir(a.Key)) == r.date }) {
			return e, true
		}
		return withoutRefs(e), true
	}
}
