package pipeline

import (
	"context"
	"os"
	"sync"
	"time"
)

// Test-only access for the package's external tests. Compiled into test binaries alone.

// FailLFSArchiveForTest makes every LFS archive fail with err, until the returned function puts
// the real archiver back. A test that uses it must not run in parallel with another backup.
func FailLFSArchiveForTest(err error) (restore func()) {
	archiveLFS = func(context.Context, string, string) error { return err }
	return func() { archiveLFS = moveIntoTar }
}

// HoldLFSArchiveForTest makes every LFS archive wait for release before it archives, whatever its
// context says: a step that does not stop with the run. started is closed as the first one
// begins. A test that uses it must not run in parallel with another backup.
func HoldLFSArchiveForTest(started chan<- struct{}, release <-chan struct{}) (restore func()) {
	var once sync.Once
	archiveLFS = func(ctx context.Context, src, dst string) error {
		once.Do(func() { close(started) })
		<-release
		return moveIntoTar(ctx, src, dst)
	}
	return func() { archiveLFS = moveIntoTar }
}

// GrowLFSArchiveForTest makes every LFS archive size bytes long, until the returned function puts the
// real archiver back. A test that uses it must not run in parallel with another backup.
func GrowLFSArchiveForTest(size int64) (restore func()) {
	archiveLFS = func(ctx context.Context, src, dst string) error {
		if err := moveIntoTar(ctx, src, dst); err != nil {
			return err
		}
		return os.Truncate(dst, size)
	}
	return func() { archiveLFS = moveIntoTar }
}

// LimitMissingLFSForTest makes n the most missing LFS objects an entry names, until the returned
// function puts the real limit back. A test that uses it must not run in parallel with another
// backup.
func LimitMissingLFSForTest(n int) (restore func()) {
	old := maxMissingLFS
	maxMissingLFS = n
	return func() { maxMissingLFS = old }
}

// ShortenInFlightGraceForTest makes a stopped run wait d for the repositories in flight, until the
// returned function puts the real grace back. A test that uses it must not run in parallel with
// another backup.
func ShortenInFlightGraceForTest(d time.Duration) (restore func()) {
	old := inFlightGrace
	inFlightGrace = d
	return func() { inFlightGrace = old }
}
