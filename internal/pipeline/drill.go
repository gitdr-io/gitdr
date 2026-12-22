package pipeline

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"gitdr.io/gitdr/internal/config"
	"gitdr.io/gitdr/internal/crypto"
	"gitdr.io/gitdr/internal/dest"
	"gitdr.io/gitdr/internal/gitexec"
)

// The restore drill: proving the backups restore, on a schedule, without a person.
//
// Every framework a buyer answers to wants restoration tested and the results recorded — SOC 2
// A1.3, ISO 27001 A.8.13, CIS v8.1 11.5, and unconditionally in NIS2's implementing regulation.
// Today that evidence is made by hand, once a year, with screenshots. Nobody in this category
// automates it, and the reason is structural: a vendor holding your backups in a proprietary
// blob store has nothing for you to compare against and cannot let you reproduce the check
// without publishing their format and their reader.
//
// gitdr can, because git is content addressed. A commit hash covers its tree, its blobs and its
// entire ancestry, so comparing a restored repository's ref-to-commit map against the map the
// signed manifest recorded is not a sample of the data — it is a proof that the histories are
// equal.
//
// # What a drill actually proves
//
// Three ref maps, and the drill checks both joins:
//
//	R  what the source advertised when the copy was made   (signed manifest, v3 `refs`)
//	B  what the bundle's own header declares               (git bundle list-heads)
//	C  what a fresh clone of that bundle contains          (git for-each-ref)
//
// B == C says the artifact restores to the history it claims to carry. That is what `restore`
// has checked since it learned to. R == B says the artifact claims to carry the history the
// source actually had — which nothing checked before v3 recorded R, and which is the half an
// auditor is really asking about. A bundle that restores perfectly to a history missing half
// the branches passes the first check and fails the second.
//
// From v0.1.23 R is read back from the mirror the bundle was written from, and the backup fails a
// copy whose bundle does not declare exactly R, so R and B are equal when a copy is made. A clone
// missing a branch or tag the source advertised before and after it fails the backup instead of
// this join (copiedrefs.go). For such a copy the second join holds the restore to the record the
// backup signed. A copy made before keeps the R of a listing taken before the clone.
//
// A copy of a repository whose HEAD named a branch that did not exist has no HEAD in R, as the
// source listed none, and none in B (gitexec.BundleAll), so neither join compares one, and a clone
// of it that checks nothing out is not a mismatch: HEAD is compared exactly when the copy recorded
// it. Changed in v0.1.23, before which such a repository had no good copy to drill.
//
// # Which copies it restores
//
// Every one the drilled manifest relies on. A repository that run copied has its copy there. One it
// skipped, because nothing had changed or because it had been copied earlier that day, relies on a
// copy an earlier run made, and the drill finds that run's manifest, checks its signature and
// restores the copy by what it records. A copy it cannot find, or whose manifest does not verify,
// is a failed repository. Up to v0.1.27 a skipped repository was left out, so on a night when
// nothing changed the drill restored nothing and exited 0.
//
// # What it does not prove
//
// Not that the repository's *content* is what somebody remembers. A commit hash covers the
// tree it points at, so equal hashes mean equal content, but if the source was already wrong
// when the copy was made then the copy is faithfully wrong. A backup can only prove it
// preserved what it was given.
//
// Not that unreferenced objects survive. A clone uses the default refspec, so a bundle's
// refs/merge-requests/* and refs/notes/* arrive as objects with nothing pointing at them. They
// are counted separately and named, never quietly folded into the matched total.
//
// Not LFS content off the checked-out tree. Restore fails on a git-lfs pointer left in the
// working tree at HEAD, and a pointer that exists only on another branch or in history is not
// read.
//
// Not LFS objects the source itself did not have when the copy was made. The manifest names them, a
// pointer to one does not fail the restore, and the report counts them (lfsmissing.go).

// DrillSchema is the versioned identifier of the drill-report contract. Like the manifest, this
// is a stable public contract: an auditor's tooling reads it, and changing it needs a version
// bump and a note in SPEC.md.
const DrillSchema = "gitdr.drill/v1"

// drillSuffix ends the key of every drill report. Before it is the UTC second the drill finished, as in
// a manifest's name.
const drillSuffix = ".drill.json"

// DrillDeps are the inputs to a drill.
type DrillDeps struct {
	Dest          dest.Destination
	Git           *gitexec.Git
	EncryptionKey []byte
	// PublicKey verifies the manifest being drilled. Without it the drill still runs and the
	// report says the manifest's signature was not checked — a drill against an unverified
	// manifest proves the artifacts restore, not that they are the ones gitdr wrote.
	PublicKey ed25519.PublicKey
	// SigningKey signs the report. A drill report is evidence, and unsigned evidence is a
	// text file anybody can write, so without a key the report is neither signed nor stored:
	// the drill writes nothing to the destination. That is `drill -no-report`, the read-only
	// proof an auditor runs with a read credential and the public key.
	SigningKey ed25519.PrivateKey
	// Retention is the run's configured retention, destination.retention, as backup reads it. The
	// report and its signature are written with it, from when they are written, on a destination
	// that confirms it is immutable, as backup writes every artifact. Zero days writes them plainly.
	Retention   config.RetentionConfig
	ToolVersion string
	Logger      *slog.Logger
	Now         func() time.Time
}

// DrillRequest selects what to drill.
type DrillRequest struct {
	// ManifestKey is the run to drill. Empty means the most recent manifest for Host/Owner.
	ManifestKey string
	Host        string
	Owner       string
	// Sample caps how many repositories are restored. Zero means all of them.
	//
	// A partial drill is honest about being one: the report records how many were eligible, how
	// many were tried and how they were picked, so nobody can read a ten-repository sample as a
	// thousand-repository guarantee. Repositories are chosen in slug order, so a sample is
	// reproducible rather than a different ten every time, and the rest are never tried by it.
	Sample int
	// WorkDir is where repositories are restored. Each is removed as soon as it is compared;
	// a drill of a large organisation would otherwise need the whole estate on disk at once.
	WorkDir string
}

// DrillReport is the evidence pack. It is signed and written to the destination beside the
// manifest it drills, so the proof is as immutable as the thing it proves.
type DrillReport struct {
	Schema      string   `json:"schema"`
	DrillID     string   `json:"drillId"`
	Tool        ToolInfo `json:"tool"`
	ManifestKey string   `json:"manifestKey"`
	// ManifestSigned records whether the manifest's own signature was checked before its
	// contents were believed. False is not a failure and is not hidden: it narrows what the
	// drill proves, from "the artifacts gitdr wrote restore" to "these artifacts restore".
	ManifestSigned bool      `json:"manifestSigned"`
	StartedAt      time.Time `json:"startedAt"`
	FinishedAt     time.Time `json:"finishedAt"`
	Status         string    `json:"status"`
	// Eligible is how many repositories the manifest says are protected, by a copy the run made or
	// by an earlier one it relied on; Drilled is how many of them this drill tried to restore.
	// They differ when Sample is set, and a reader must be able to see that without reading the
	// repo list. A repository the run failed, or one with no commits, has no copy to restore and is
	// in neither.
	Eligible int `json:"eligible"`
	Drilled  int `json:"drilled"`
	// SampledBy says how the drilled repositories were picked when they are not all of them:
	// SampleSlugOrder. Absent when every eligible one was drilled, and in the samples of v0.1.27 and
	// earlier, which were in slug order too.
	SampledBy string      `json:"sampledBy,omitempty"`
	Repos     []DrillRepo `json:"repos"`
	// WrittenOver is the objects the drill read from underneath something that was put on top of them,
	// sorted by key: manifests, bundles and LFS archives (writtenover.go). The copies restore, and
	// somebody who should not have written over them. Absent when there was none, which is true of
	// every report up to v0.1.27: a drill failed on such an object.
	WrittenOver []WrittenOver `json:"writtenOver,omitempty"`
}

// SourceLacked says which of the drilled copies lack LFS objects because the source did not have
// them, in one line, "" when none does.
func (r *DrillReport) SourceLacked() string {
	var lacked sourceLacked
	for _, repo := range r.Repos {
		lacked.add(repo.Slug, repo.LFSObjectsMissing)
	}
	return lacked.String()
}

// SampleSlugOrder is DrillReport.SampledBy for a sample of the first repositories in slug order: the
// same ones every time.
const SampleSlugOrder = "slug-order"

// DrillResult is a drill's report and where it was stored.
//
// The key sits beside the report and never inside it, the same split as BackupResult: the
// report is signed over its exact bytes, and a document that named its own location would have
// to be signed after that location was chosen.
type DrillResult struct {
	Report *DrillReport
	// ReportKey is the object key the signed report was stored under, the value
	// `verify -drill` expects. Empty when nothing was stored: the drill ran without a signing
	// key, or the destination refused the write (ErrReportNotStored).
	ReportKey string
}

// DrillRepo is one repository's drill outcome.
type DrillRepo struct {
	Slug   string `json:"slug"`
	Status string `json:"status"` // success | failed
	Error  string `json:"error,omitempty"`

	// CopyManifestKey is the manifest of the run that made the copy, when that is not the manifest
	// the report is about: the drilled run skipped the repository and relied on an earlier copy.
	// The copy was held to that manifest's signature, checksums and refs, and it is the key
	// `restore -manifest` takes for this repository. Absent when the drilled manifest holds the
	// copy itself, and when the drill found no copy it could restore.
	CopyManifestKey string `json:"copyManifestKey,omitempty"`

	// SourceRefs is how many refs the signed manifest says the source advertised. Zero for a
	// copy made by a pre-v3 gitdr, where the drill can still prove the bundle restores and
	// cannot prove it matches the source.
	SourceRefs int `json:"sourceRefs"`
	// BundleRefs is how many the bundle's own header declares.
	BundleRefs int `json:"bundleRefs"`
	// RestoredRefs is how many of those the restored repository carries at the same object.
	RestoredRefs int `json:"restoredRefs"`
	// Unreferenced names refs the bundle declares that a clone's refspec does not create.
	// Counted apart from RestoredRefs rather than folded into it.
	Unreferenced []string `json:"unreferenced,omitempty"`
	// SourceMatch says whether the bundle declares exactly what the source advertised. Null
	// when the manifest recorded no source refs, which is not the same as false.
	SourceMatch *bool `json:"sourceMatch,omitempty"`
	// Mismatches name what did not line up, in ref order, so the first one named is stable.
	Mismatches []string `json:"mismatches,omitempty"`
	// LFSObjectsMissing is how many LFS objects the manifest of this copy says the source did not
	// have, which that manifest names. The drill does not fail over them. Absent when it names none,
	// which is true of every report written before the field was.
	LFSObjectsMissing int `json:"lfsObjectsMissing,omitempty"`
}

// Drill restores repositories from a signed manifest and proves what came back. The result is
// nil only when there was no manifest to drill; otherwise it carries the report, whatever the
// error says.
func Drill(ctx context.Context, d DrillDeps, req DrillRequest) (*DrillResult, error) {
	now := d.Now
	if now == nil {
		now = time.Now
	}
	log := d.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	started := now().UTC()
	under := &underneath{log: log}

	key, m, signed, err := loadManifestForDrill(ctx, d, req, started, under)
	if err != nil {
		return nil, err
	}

	copies := newDrillCopies(d, key, m, log)
	copies.search.under = under
	eligible := make([]RepoEntry, 0, len(m.Repos))
	for _, e := range m.Repos {
		if copies.protected(ctx, e) {
			eligible = append(eligible, e)
		}
	}
	sort.Slice(eligible, func(i, j int) bool { return eligible[i].Slug < eligible[j].Slug })

	report := &DrillReport{
		Schema:         DrillSchema,
		DrillID:        newRunID(started),
		Tool:           ToolInfo{Name: "gitdr", Version: d.ToolVersion},
		ManifestKey:    key,
		ManifestSigned: signed,
		StartedAt:      started,
		Eligible:       len(eligible),
	}
	chosen := eligible
	if req.Sample > 0 && req.Sample < len(chosen) {
		chosen = chosen[:req.Sample]
		report.SampledBy = SampleSlugOrder
	}
	report.Drilled = len(chosen)

	allOK := true
	for _, entry := range chosen {
		var res DrillRepo
		if made, err := copies.of(ctx, entry); err != nil {
			res = DrillRepo{Slug: entry.Slug, Status: StatusFailed, Error: err.Error(), SourceRefs: len(entry.Refs)}
		} else {
			res = drillOne(ctx, d, req, made, m, signed, log, under)
			if made.manifestKey != key {
				res.CopyManifestKey = made.manifestKey
			}
		}
		if res.Status != StatusSuccess {
			allOK = false
		}
		report.Repos = append(report.Repos, res)
	}

	report.FinishedAt = now().UTC()
	report.Status = statusString(allOK)
	report.WrittenOver = under.all()

	// Both failures are surfaced, and the repository verdict is the one that decides the exit
	// code. Storing the report first and returning early would report a drill that found a
	// broken backup as a storage problem, which is the more forgiving of the two answers.
	var errs []error
	if !allOK {
		errs = append(errs, ErrDrillFailures)
	}
	reportKey, err := uploadDrill(ctx, d, report, req, log)
	if err != nil {
		errs = append(errs, fmt.Errorf("%w: %w", ErrReportNotStored, err))
	}
	return &DrillResult{Report: report, ReportKey: reportKey}, errors.Join(errs...)
}

// The two ways a drill ends badly, kept apart because they mean opposite things to whoever
// reads the result.
//
// A drill that found a repository which does not come back is a statement about the customer's
// backups. A drill that restored everything and could not store its signed report is a
// statement about this run's bookkeeping: the backups were proved and the proof was not filed.
// Collapsing them, which is what a single non-zero exit did, made the engine assert a restore
// failure it had not observed. That is the same unearned negative WormVerdict exists to prevent
// on the other side of the product.
//
// Both are still failures. `drill` never exits zero on either.
var (
	ErrDrillFailures   = errors.New("drill completed with failures")
	ErrReportNotStored = errors.New("store drill report")
)

// drillCopies finds the copy each entry of the drilled manifest relies on.
type drillCopies struct {
	key    string // the drilled manifest
	m      *Manifest
	search *copySearch
}

func newDrillCopies(d DrillDeps, key string, m *Manifest, log *slog.Logger) *drillCopies {
	skipped := map[string]RepoEntry{}
	for _, e := range m.Repos {
		if e.Status == StatusSkipped {
			skipped[e.Slug] = e
		}
	}
	// An earlier manifest holds the refs of every repository its run covered, and all this needs of
	// it is the copies the drilled run relied on. Their refs are the ones the drilled manifest
	// carries, so they are held once, and a drill of a large organisation takes about the memory of
	// the manifest it drills however many runs its copies come from.
	c := &drillCopies{key: key, m: m}
	c.search = newCopySearch(d.Dest, d.PublicKey, log, func(e RepoEntry) (RepoEntry, bool) {
		skip, ok := skipped[e.Slug]
		if !ok {
			return e, false
		}
		if skip.CopiedAt != nil && (e.Status != StatusSuccess || e.CopiedAt == nil || !e.CopiedAt.Equal(*skip.CopiedAt)) {
			return withoutRefs(e), true
		}
		if slices.Equal(e.Refs, skip.Refs) {
			e.Refs = skip.Refs
		}
		return e, true
	})
	// The drilled manifest has been read, and it holds no copy of a repository it skipped.
	c.search.loaded[key] = &searchedManifest{finishedAt: m.FinishedAt}
	return c
}

// protected reports whether the manifest says there is a copy of this repository to restore: one the
// run made, or one it skipped the repository on.
//
// A repository with no commits has metadata and no history, so there is nothing to restore. A run
// says so the first time that day. A rerun says only that the repository was already backed up,
// with no copiedAt, and up to v0.1.20 every rerun said it that way of every repository, so the
// first run's manifest tells the two apart. A skip nothing explains is taken for a copy, and fails
// if there is none.
func (c *drillCopies) protected(ctx context.Context, e RepoEntry) bool {
	switch {
	case e.Status == StatusSuccess:
		return true
	case e.Status != StatusSkipped || e.Reason == ReasonEmpty:
		return false
	case e.CopiedAt != nil:
		return true
	}
	_, found, _, err := c.find(ctx, e)
	return err != nil || found == nil || found.entry.Reason != ReasonEmpty
}

// of returns the copy this entry relies on, with the manifest of the run that made it, or why there
// is none the drill can stand behind.
func (c *drillCopies) of(ctx context.Context, e RepoEntry) (recordedCopy, error) {
	if e.Status == StatusSuccess {
		return recordedCopy{manifestKey: c.key, finishedAt: c.m.FinishedAt, entry: e}, nil
	}
	copied := "made earlier that day"
	if e.CopiedAt != nil {
		copied = "made at " + e.CopiedAt.UTC().Format(time.RFC3339)
	}
	dirs, found, rep, err := c.find(ctx, e)
	switch {
	case err != nil:
		return recordedCopy{}, fmt.Errorf("the run skipped it and relies on the copy %s; looking for the manifest that records it failed: %w", copied, err)
	case found == nil:
		why := ""
		switch {
		case rep.named != nil:
			why = fmt.Sprintf("; %s records it as %s", rep.namedIn, rep.named.Status)
		case rep.firstPassed != nil:
			why = fmt.Sprintf("; %d could not be relied on, the first because %v", rep.passed, rep.firstPassed)
		}
		return recordedCopy{}, fmt.Errorf("the run skipped it and relies on the copy %s, and no manifest that verifies records that copy: looked at %d under %s/%s",
			copied, rep.seen, strings.Join(dirs, "/, "), why)
	case len(e.Refs) > 0 && !sameRefs(entriesToRefs(e.Refs), entriesToRefs(found.entry.Refs)):
		return recordedCopy{}, fmt.Errorf("the run skipped it as unchanged, but %s and the manifest that records the copy, %s, list different refs for it", c.key, found.manifestKey)
	}
	return *found, nil
}

// find looks for the copy a skipped entry relies on, and returns where it looked.
func (c *drillCopies) find(ctx context.Context, e RepoEntry) ([]string, *recordedCopy, copySearchReport, error) {
	i := strings.LastIndex(e.Slug, "/")
	if i < 0 {
		return nil, nil, copySearchReport{}, fmt.Errorf("unreadable slug %q", e.Slug)
	}
	host, owner, name := c.m.Source.Host, e.Slug[:i], e.Slug[i+1:]
	dirs := copyDirs(path.Dir(c.key), host, owner)
	if e.CopiedAt != nil {
		found, rep, err := c.search.madeAt(ctx, dirs, e.Slug, *e.CopiedAt, c.m.FinishedAt)
		return dirs, found, rep, err
	}
	// A same-day rerun that does not say when the copy was made. It found it under the date the
	// run started, which is how a restore by date finds it.
	bundleKey, _, _ := artifactKeys(host, owner, name, c.m.StartedAt.UTC().Format("2006-01-02"))
	metaKey := path.Join(path.Dir(bundleKey), name+".meta.json")
	found, rep, err := c.search.find(ctx, dirs, c.m.StartedAt.UTC(), e.Slug, []string{bundleKey, metaKey}, c.m.FinishedAt)
	return dirs, found, rep, err
}

// drillOne restores one copy and compares what came back. made is the copy and the manifest of the
// run that made it: the drilled one, or an earlier one the drilled run relied on.
func drillOne(ctx context.Context, d DrillDeps, req DrillRequest, made recordedCopy, m *Manifest, signed bool, log *slog.Logger, under *underneath) DrillRepo {
	entry := made.entry
	out := DrillRepo{Slug: entry.Slug, Status: StatusSuccess, SourceRefs: len(entry.Refs), LFSObjectsMissing: len(entry.LFSMissing)}

	host, owner, name, date, err := locate(m, entry)
	if err != nil {
		out.Status = StatusFailed
		out.Error = err.Error()
		return out
	}

	// Each repository is judged by the manifest of the run that made its copy, verified once
	// before anything was restored from it, and not by whichever manifest of that date a restore
	// finds first. Looking again cost a listing and a verified fetch of every manifest of the
	// day, per repository.
	//
	// What passes here is what `gitdr restore -manifest <that manifest> -repo <slug>` restores:
	// the same verified manifest, the same entry, the same checks.
	var verified *restoreChecks
	var unverified *RepoEntry
	if !signed {
		unverified = &entry
	} else {
		bundleKey, _, lfsKey := artifactKeys(host, owner, name, date)
		c := recordedChecks(made.manifestKey, d.PublicKey, entry, bundleKey, lfsKey)
		if c.bundle.SHA256 == "" {
			out.Status = StatusFailed
			out.Error = fmt.Sprintf("the manifest %s records no bundle at %s", made.manifestKey, bundleKey)
			return out
		}
		verified = &c
	}

	dir, err := os.MkdirTemp(req.WorkDir, "gitdr-drill-")
	if err != nil {
		out.Status = StatusFailed
		out.Error = fmt.Sprintf("workdir: %v", err)
		return out
	}
	// Removed as soon as it is compared. A drill of a thousand repositories would otherwise
	// need the whole organisation on disk at once, which is the difference between a drill
	// that runs nightly and one nobody turns on.
	defer func() { _ = os.RemoveAll(dir) }()

	restored, err := Restore(ctx, RestoreDeps{
		Dest: d.Dest, Git: d.Git, EncryptionKey: d.EncryptionKey,
		PublicKey: d.PublicKey, Logger: log,
	}, RestoreRequest{
		Host: host, Owner: owner, Name: name, Date: date,
		OutDir:     path.Join(dir, name),
		verified:   verified,
		unverified: unverified,
		under:      under,
	})
	if err != nil {
		out.Status = StatusFailed
		out.Error = err.Error()
		return out
	}

	out.BundleRefs = restored.Refs.Declared
	out.RestoredRefs = restored.Refs.Matched
	out.Unreferenced = restored.Refs.Unreferenced
	for _, mm := range restored.Refs.Mismatches {
		out.Mismatches = append(out.Mismatches, mm.String())
	}
	// No verdict on those numbers here, deliberately. `Restore` fails on a ref mismatch before
	// it returns, so a branch checking it again could never fire — and unreachable code that
	// reads as a check is worse than no check, because a reviewer counts it as one. The
	// numbers are still recorded, because they are the evidence: a reader of this report needs
	// to see how much was compared, not just that nothing objected.
	//
	// Established by deleting `if !refs.OK()` from Restore's caller and watching nothing fail.

	// The second join, and the one nothing could check before the manifest recorded source
	// refs: does what came back carry the history the source actually had? A bundle written
	// from a half-fetched mirror passes every check above and fails this one. From v0.1.23 the
	// backup holds the clone to the source's listing and the bundle to the clone (copiedrefs.go),
	// and for a copy it made this holds what came back to the record it signed.
	//
	// Left null rather than false for a copy made by a pre-v3 gitdr. "Not recorded" and "did
	// not match" are different answers and a reader must be able to tell them apart.
	if len(entry.Refs) > 0 {
		src, err := CompareSourceRefs(ctx, d.Git, entriesToRefs(entry.Refs), path.Join(dir, name))
		match := err == nil && src.OK()
		out.SourceMatch = &match
		if !match {
			out.Status = StatusFailed
			out.Error = "the restored repository does not carry the refs the source advertised when it was copied"
			if err != nil {
				out.Error = err.Error()
			}
			for _, mm := range src.Mismatches {
				out.Mismatches = append(out.Mismatches, "source: "+mm.Describe("the source advertised"))
			}
		}
	}
	return out
}

// locate works out which dated artifact belongs to this entry.
//
// Parsed from the end of the key, not the start. An artifact lives at
//
//	{host}/{owner}/{name}/{YYYY-MM-DD}/{name}.bundle
//
// and `owner` can be more than one segment: GitLab groups nest, so a real key from a real run
// reads `gitlab.com/pitici/gitdr/gitdr/2026-09-02/gitdr.bundle`. Counting from the front gave
// owner "pitici" and name "gitdr", and the restore then looked under
// `gitlab.com/pitici/manifests/` — a path that does not exist. Every drill of a GitLab project
// in a subgroup failed with a message about the wrong date.
//
// Found by running a backup and a drill against a real project. No unit test would have: the
// fixtures all use a single-segment owner, which is every GitHub repository and only some
// GitLab ones.
func locate(m *Manifest, entry RepoEntry) (host, owner, name, date string, err error) {
	for _, a := range entry.Artifacts {
		if host, owner, name, date, ok := splitArtifactKey(a.Key); ok {
			return host, owner, name, date, nil
		}
	}

	owner, name, found := strings.Cut(entry.Slug, "/")
	if !found {
		return "", "", "", "", fmt.Errorf("unreadable slug %q", entry.Slug)
	}
	return m.Source.Host, owner, name, "", fmt.Errorf("no artifact key to locate %q by", entry.Slug)
}

// splitArtifactKey reads {host}/{owner}/{name}/{date}/{file} from the end, because the owner can
// be more than one segment. See locate.
func splitArtifactKey(key string) (host, owner, name, date string, ok bool) {
	parts := strings.Split(key, "/")
	// host + owner(1+) + name + date + file
	if len(parts) < 5 {
		return "", "", "", "", false
	}
	return parts[0], strings.Join(parts[1:len(parts)-3], "/"), parts[len(parts)-3], parts[len(parts)-2], true
}

// loadManifestForDrill reads the manifest the drill is about: the one named, or the newest filed
// directly under {host}/{owner}/manifests/ and not named later than now. Either way it comes
// through the one loader, and a manifest it refuses is not drilled.
//
// Refused, not recorded. Drilling a manifest whose signature does not match, or a signed document
// that is not a manifest, or a copy of an old manifest under a newer name, would produce evidence
// about something other than what the report names, which is worse than no evidence.
func loadManifestForDrill(ctx context.Context, d DrillDeps, req DrillRequest, now time.Time, under *underneath) (string, *Manifest, bool, error) {
	key := req.ManifestKey
	if key == "" {
		dir := path.Join(req.Host, req.Owner, "manifests")
		newest, err := newestManifest(ctx, d.Dest, dir, now)
		if err != nil {
			return "", nil, false, err
		}
		if newest == "" {
			return "", nil, false, fmt.Errorf("no manifest to drill under %s/", dir)
		}
		key = newest
	}
	m, err := loadManifest(ctx, d.Dest, d.PublicKey, key, under)
	if err != nil {
		return "", nil, false, err
	}
	return key, m, d.PublicKey != nil, nil
}

// uploadDrill stores the report and its signature beside the manifest it drills, and returns
// the key it stored the report under.
//
// Written through the same create-only path as everything else, so a drill report cannot be
// replaced by a later one that says something more comfortable, and locked as the artifacts are
// (reportRetention), so it cannot be deleted while the copies it proves are kept.
//
// Without a signing key it stores nothing and returns no key. This is the only read-only path,
// and `drill -no-report` is built on it rather than beside it: a second way of skipping the write
// would be a second place for a write to slip back in.
func uploadDrill(ctx context.Context, d DrillDeps, report *DrillReport, req DrillRequest, log *slog.Logger) (string, error) {
	if d.Dest == nil || d.SigningKey == nil {
		log.Info("nothing stored: this drill ran without a signing key, so there is no signed report to keep")
		return "", nil
	}
	canon, err := json.Marshal(report)
	if err != nil {
		return "", err
	}
	base := path.Dir(path.Dir(report.ManifestKey)) // {host}/{namespace}, or {host} when the manifest is filed there
	key := path.Join(base, "drills", report.FinishedAt.UTC().Format(manifestStamp)+drillSuffix)
	ret := reportRetention(ctx, d, report.FinishedAt, log)

	// Retried like every other write in the pipeline. A drill is the most expensive command in
	// the product, so a blip on the last PUT should not cost the whole proof. It does not make
	// the failure impossible - a prefix-denied policy fails all three times - which is why the
	// exit code still has to distinguish this from a restore that did not come back.
	if err := retry(ctx, 3, time.Second, func() error {
		_, err := d.Dest.PutImmutable(ctx, key, strings.NewReader(string(canon)), int64(len(canon)), ret)
		return err
	}); err != nil {
		return "", err
	}
	sig := base64.StdEncoding.EncodeToString(crypto.Sign(d.SigningKey, canon))
	if err := retry(ctx, 3, time.Second, func() error {
		_, err := d.Dest.PutImmutable(ctx, key+".sig", strings.NewReader(sig), int64(len(sig)), ret)
		return err
	}); err != nil {
		return "", err
	}

	// Say where it went.
	//
	// The report is the evidence and nothing else names its location: the key is derived here
	// and was never printed, so an operator had no supported way to fetch the document they
	// had just produced, and a reader of the report would have had to re-derive the path from
	// the manifest key — a second copy of a rule, which drifts.
	//
	// Not a field on the report: the signature covers the report's exact bytes, so a report
	// naming its own key would have to be signed after the key was chosen. The key is returned
	// instead and `drill --output json` prints it beside the report as `reportKey`. The log line
	// still carries it too, as a stopgap for consumers written before 0.1.19 that read it from
	// here. It is not part of the output contract; `reportKey` is.
	log.Info("drill report written", "key", key, "signature", key+".sig")
	return key, nil
}

// reportRetention is the retention the report and its signature are written with: the configured
// mode, until the configured days after now, as backup asks of every artifact (backupRun.retention)
// and on the same condition, a destination that confirms it is immutable. A store without Object
// Lock refuses lock headers, and one that will not say what it locks is sent none, so there the
// report is written plainly, as the artifacts were.
func reportRetention(ctx context.Context, d DrillDeps, now time.Time, log *slog.Logger) dest.Retention {
	if d.Retention.Days <= 0 {
		return dest.Retention{}
	}
	st, err := d.Dest.VerifyWorm(ctx)
	if err != nil || !st.Verdict.Immutable() {
		log.Warn("the drill report is written without retention: the destination is not confirmed immutable",
			"verdict", st.Verdict.Wire(), "details", st.Details, "err", err)
		return dest.Retention{}
	}
	mode := dest.RetentionMode(strings.ToUpper(strings.TrimSpace(d.Retention.Mode)))
	return dest.Retention{Mode: mode, Until: now.UTC().Add(time.Duration(d.Retention.Days) * 24 * time.Hour)}
}

// LocateForTest exposes locate to the package's external tests. The parsing it does was wrong
// in a way only a real repository path revealed, so it is worth testing directly rather than
// only through a drill.
func LocateForTest(m *Manifest, e RepoEntry) (string, string, string, string, error) {
	return locate(m, e)
}
