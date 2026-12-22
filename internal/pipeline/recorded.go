package pipeline

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"gitdr.io/gitdr/internal/dest"
)

// What counts as a copy, for a same-day rerun and for a restore by date.
//
// Both ask one question about a date folder, {host}/{owner}/{name}/{date}/: did a run finish a
// copy there, and which one. Up to v0.1.20 they answered it two ways. The rerun took any bundle,
// or any metadata, under the date as a finished copy, so a copy whose checksum or LFS archive
// never landed was skipped as "already backed up" and counted as protected. Restore by date took
// any manifest entry that named the bundle, the entry of a repository that failed among them.
//
// One rule now, and it is restore's search. A copy for date D is recorded when a manifest filed in
// the repository's namespace, in one above it or at the host, and named for D or the day after,
// has an entry for the repository that records the artifact as a copy that run made: a success
// that lists it, or for a repository with no commits, a skip as ReasonEmpty that lists its
// metadata. A failed entry lists what its run wrote, and that is not a copy.

// recordsCopy reports whether e records the artifact at key as part of a copy of slug that its
// run made.
func recordsCopy(e RepoEntry, slug, key string) bool {
	if e.Slug != slug {
		return false
	}
	switch {
	case e.Status == StatusSuccess:
	case e.Status == StatusSkipped && e.Reason == ReasonEmpty:
	default:
		return false
	}
	return namesArtifact(e, key)
}

// namesArtifact reports whether e lists the artifact at key, whatever its status.
func namesArtifact(e RepoEntry, key string) bool {
	for _, a := range e.Artifacts {
		if a.Key == key {
			return true
		}
	}
	return false
}

// copiedAtOf is when the copy an entry relies on was made: its copiedAt, or for an entry that has
// refs and no copiedAt, the finish of the manifest that holds it. Only a manifest from before
// copiedAt was carried through skips has that shape.
func copiedAtOf(e RepoEntry, finished time.Time) *time.Time {
	if e.CopiedAt != nil {
		at := *e.CopiedAt
		return &at
	}
	if len(e.Refs) == 0 {
		return nil
	}
	at := finished
	return &at
}

// recordedCopy is a copy a manifest records, with the manifest that records it.
type recordedCopy struct {
	manifestKey string
	finishedAt  time.Time
	entry       RepoEntry
}

// copySearchReport is what a search passed over, for an error that says why it found nothing.
type copySearchReport struct {
	seen   int // manifests looked at
	passed int // of those, the ones that could not be read or were refused
	// firstPassed is why the first of the passed ones was passed over.
	firstPassed error
	// unread is the first passed one the store did not hand over. Such a search has not shown that
	// no manifest records the copy, where one that refused what it read has.
	unread error
	// tooLarge counts the passed ones that were past the cap, and largest is the first of them.
	tooLarge int
	largest  *manifestTooLarge
	// named is the first entry for the repository that lists the artifact without recording it
	// as a copy, a failed one, and namedIn the manifest that holds it.
	named   *RepoEntry
	namedIn string
}

// pass counts a manifest that was passed over because of err.
func (rep *copySearchReport) pass(err error) {
	rep.passed++
	if rep.firstPassed == nil {
		rep.firstPassed = err
	}
	var large *manifestTooLarge
	if errors.As(err, &large) {
		if rep.tooLarge == 0 {
			rep.largest = large
		}
		rep.tooLarge++
		return
	}
	var refused *manifestRefused
	if rep.unread == nil && !errors.As(err, &refused) {
		rep.unread = err
	}
}

// copySearch finds the manifest that records a copy, and keeps what it read for the next
// question. A restore asks once. A same-day rerun asks for every repository with objects under
// the date, a drill and the next run for every one that did not change, and each finds most of them
// in the same few manifests, so each listing and each manifest is read once per run.
type copySearch struct {
	dst dest.Destination
	pub ed25519.PublicKey // nil: a manifest's signature is not checked
	log *slog.Logger
	// keep is what is worth keeping of an entry, and whether anything is; nil keeps every entry
	// whole. Refs are most of a manifest, so a caller that reads several drops those it will not use.
	keep func(RepoEntry) (RepoEntry, bool)
	// under looks for a manifest that was written over, for a restore and a drill. Nil in a backup.
	under *underneath

	mu       sync.Mutex
	listings map[string][]dest.Object
	filed    map[string][]filedManifest
	loaded   map[string]*searchedManifest
}

// filedManifest is a manifest as a listing shows it.
type filedManifest struct {
	key      string
	size     int64
	finished time.Time // when its name says its run finished
	unsigned bool      // the listing has no signature beside it, and the search needs one
}

// searchedManifest is what a search kept of one manifest.
type searchedManifest struct {
	finishedAt time.Time
	err        error                // why it cannot be relied on; nil when it can
	entries    map[string]RepoEntry // the kept repositories' entries, by slug
}

func newCopySearch(d dest.Destination, pub ed25519.PublicKey, log *slog.Logger, keep func(RepoEntry) (RepoEntry, bool)) *copySearch {
	return &copySearch{
		dst: d, pub: pub, log: orDefault(log), keep: keep,
		listings: map[string][]dest.Object{}, filed: map[string][]filedManifest{}, loaded: map[string]*searchedManifest{},
	}
}

// withoutRefs is e without its refs. An entry with no copiedAt keeps them, because having them is
// what dates it (copiedAtOf).
func withoutRefs(e RepoEntry) RepoEntry {
	if e.CopiedAt != nil {
		e.Refs = nil
	}
	return e
}

// find returns the copy of slug a manifest records at one of keys, or nil when none does.
//
// It looks where backup files a manifest, in restore's order: dirs, deepest first, and in each the
// manifests named for day and then for the day after, newest first. A run files its manifest under
// the deepest namespace holding every repository it covered and names it for the moment it
// finished, which is the date of the copy or, for a run that crossed midnight UTC, the day after.
// notAfter, when set, leaves out a manifest named later than it, which no run that has finished
// can have written.
//
// A manifest that cannot be read, or that the loader refuses, is passed over with a warning and
// counted. Passing over it trusts nothing.
func (s *copySearch) find(ctx context.Context, dirs []string, day time.Time, slug string, keys []string, notAfter time.Time) (*recordedCopy, copySearchReport, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var rep copySearchReport
	for _, dir := range dirs {
		for _, on := range []time.Time{day, day.AddDate(0, 0, 1)} {
			prefix := path.Join(dir, on.Format("20060102"))
			objs, err := s.list(ctx, prefix)
			if err != nil {
				return nil, rep, fmt.Errorf("list manifests under %s: %w", prefix, err)
			}
			sizes := listedSizes(objs)
			for _, key := range filedManifests(objs, dir) {
				if !notAfter.IsZero() {
					at, err := time.Parse(manifestStamp, strings.TrimSuffix(path.Base(key), manifestSuffix))
					if err != nil || at.After(notAfter) {
						continue
					}
				}
				rep.seen++
				m := s.load(ctx, filedManifest{key: key, size: sizes[key]})
				if m.err != nil {
					rep.pass(m.err)
					continue
				}
				e, ok := m.entries[slug]
				if !ok {
					continue
				}
				for _, k := range keys {
					if recordsCopy(e, slug, k) {
						return &recordedCopy{manifestKey: key, finishedAt: m.finishedAt, entry: e}, rep, nil
					}
				}
				if rep.named == nil {
					for _, k := range keys {
						if namesArtifact(e, k) {
							named := e
							rep.named, rep.namedIn = &named, key
							break
						}
					}
				}
			}
		}
	}
	return nil, rep, nil
}

// maxManifestsPerCopy is how many manifests of one directory madeAt looks at for one copy.
const maxManifestsPerCopy = 50

// madeAt returns the copy of slug made at copiedAt, the moment a skip carries forward, from the
// manifest of the run that made it, or nil when none records it.
//
// It is find for a caller that knows when the copy was made and not where it is filed: the same
// loader, the same passing over, and a copy is a success, as there. A run names its manifest for
// the moment it finished, so the one that made the copy is the first named at or after copiedAt,
// or close behind it when other jobs filed theirs while it ran. Read oldest first from there, the
// copy is found in one read however many runs there have been since.
//
// The walk of a directory ends at a run that relied on the same copy. That run had read the
// manifest that records it, so no later one can be it. It also ends after maxManifestsPerCopy, and
// at notAfter, when the run that asks finished.
func (s *copySearch) madeAt(ctx context.Context, dirs []string, slug string, copiedAt, notAfter time.Time) (*recordedCopy, copySearchReport, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var rep copySearchReport
	from := copiedAt.UTC().Truncate(time.Second) // a name has no fraction of a second
	for _, dir := range dirs {
		filed, err := s.filedIn(ctx, dir)
		if err != nil {
			return nil, rep, fmt.Errorf("list manifests under %s/: %w", dir, err)
		}
		first, _ := slices.BinarySearchFunc(filed, from, func(f filedManifest, at time.Time) int { return f.finished.Compare(at) })
		for i, f := range filed[first:] {
			if i == maxManifestsPerCopy || f.finished.After(notAfter) {
				break
			}
			rep.seen++
			m := s.load(ctx, f)
			if m.err != nil {
				rep.pass(m.err)
				continue
			}
			e, ok := m.entries[slug]
			if !ok {
				continue
			}
			if at := copiedAtOf(e, m.finishedAt); at == nil || !at.Equal(copiedAt) {
				continue
			}
			if e.Status == StatusSuccess {
				return &recordedCopy{manifestKey: f.key, finishedAt: m.finishedAt, entry: e}, rep, nil
			}
			break
		}
	}
	return nil, rep, nil
}

// copyDirs is where the manifest of a copy that a run relies on can be filed: own, where the run
// files its manifest and found the previous ones, and then everywhere a restore would look for a
// repository of owner's. A same-day rerun can rely on a copy that a job over fewer repositories
// made, whose manifest is filed deeper.
func copyDirs(own, host, owner string) []string {
	dirs := []string{own}
	for _, dir := range manifestSearchDirs(host, owner) {
		if dir != own {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

// filedIn is the manifests filed directly in dir, oldest first, listed once per search. One whose
// name is not a time is left out, as the loader would refuse it. Called with s.mu held.
func (s *copySearch) filedIn(ctx context.Context, dir string) ([]filedManifest, error) {
	if filed, ok := s.filed[dir]; ok {
		return filed, nil
	}
	objs, err := s.dst.List(ctx, dir+"/")
	if err != nil {
		return nil, err
	}
	sizes := listedSizes(objs)
	var filed []filedManifest
	for _, key := range slices.Backward(filedManifests(objs, dir)) {
		at, err := time.Parse(manifestStamp, strings.TrimSuffix(path.Base(key), manifestSuffix))
		if err != nil {
			continue
		}
		_, signed := sizes[key+".sig"]
		filed = append(filed, filedManifest{key: key, size: sizes[key], finished: at, unsigned: s.pub != nil && !signed})
	}
	s.filed[dir] = filed
	return filed, nil
}

// list is the destination's listing of prefix, read once per search. Called with s.mu held.
func (s *copySearch) list(ctx context.Context, prefix string) ([]dest.Object, error) {
	if objs, ok := s.listings[prefix]; ok {
		return objs, nil
	}
	objs, err := s.dst.List(ctx, prefix)
	if err != nil {
		return nil, err
	}
	s.listings[prefix] = objs
	return objs, nil
}

// load reads the manifest f once per search, with the loader's checks, and keeps what the search
// keeps of its entries and nothing else. One the listing already rules out, because it is past the
// cap or has no signature, is refused before it is fetched. A listing shows what is on top, so the
// one gitdr stored can still be underneath any of them. Called with s.mu held.
func (s *copySearch) load(ctx context.Context, f filedManifest) *searchedManifest {
	if m, ok := s.loaded[f.key]; ok {
		return m
	}
	entries := map[string]RepoEntry{}
	err := oversized(f.key, f.size)
	if err == nil && f.unsigned {
		err = refuseManifest("manifest %s has no signature stored beside it", f.key)
	}
	each := func(e RepoEntry) {
		if s.keep != nil {
			var ok bool
			if e, ok = s.keep(e); !ok {
				return
			}
		}
		// One entry per repository is what a run writes. A second is not believed over the
		// first.
		if _, dup := entries[e.Slug]; !dup {
			entries[e.Slug] = e
		}
	}
	var head manifestHead
	if err == nil {
		head, err = readManifestEntries(ctx, s.dst, s.pub, f.key, each)
	}
	if err != nil {
		if raw, why := s.under.manifest(ctx, s.dst, s.pub, f.key); raw == nil {
			err = besides(err, why)
		} else {
			clear(entries) // what the refused one had
			head, err = manifestEntriesIn(raw, f.key, each)
		}
	}
	out := &searchedManifest{finishedAt: head.FinishedAt, entries: entries}
	if err != nil {
		out = &searchedManifest{err: err}
		s.log.Warn("skipping a manifest that cannot be relied on", "manifest", f.key, "err", err)
	}
	s.loaded[f.key] = out
	return out
}
