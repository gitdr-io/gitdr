package pipeline

import (
	"fmt"

	"gitdr.io/gitdr/internal/config"
	"gitdr.io/gitdr/internal/gitexec"
	"gitdr.io/gitdr/internal/source"
)

// backup.maxRepoSize, the most one repository may take.
//
// How large a repository is, is up to whoever can push to it, and a run copies through a scratch
// disk that the repositories in flight share. One that fills it fails the others with it. Over the
// limit a repository fails on its own, by name.
//
// The limit is on the git data and the LFS objects together, as the clone has them on the scratch
// disk, and again on the archive and the bundle made from them. The mirror goes before anything is
// encrypted, and files are encrypted one at a time, so a repository never holds more than twice the
// limit there. What the source says of a size fails a repository sooner, and never passes one.

// overLimit is the error of a repository over the limit: the limit, and what takes how much.
func overLimit(limit config.Size, what string, args ...any) error {
	return fmt.Errorf("over backup.maxRepoSize (%s): %s", limit, fmt.Sprintf(what, args...))
}

// saidTooLarge is the error of a repository that is over the limit by the source's own word, nil when
// the source says less or does not say.
func saidTooLarge(repo source.Repo, limit config.Size) error {
	if said := repo.SizeKB << 10; limit > 0 && said > int64(limit) {
		return overLimit(limit, "the source says it takes %s, so it was not cloned", limit.Amount(said))
	}
	return nil
}

// cloneTakes is how much of the limit a clone takes, and an error when that is more than there is. 0
// when there is no limit.
func cloneTakes(mirror string, limit config.Size) (int64, error) {
	if limit <= 0 {
		return 0, nil
	}
	takes, err := gitexec.DiskUse(mirror)
	if err != nil {
		return 0, fmt.Errorf("measure the clone: %w", err)
	}
	if takes > int64(limit) {
		return 0, overLimit(limit, "its clone takes %s", limit.Amount(takes))
	}
	return takes, nil
}
