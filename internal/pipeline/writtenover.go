package pipeline

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"gitdr.io/gitdr/internal/crypto"
	"gitdr.io/gitdr/internal/dest"
)

// Reading what gitdr stored after somebody wrote over it.
//
// gitdr writes a key once, and an object lock holds what it wrote. Neither holds the key. Whoever else
// can write to the bucket can put another version on top of an object, or a delete marker, and a read
// of the key gets that. What gitdr stored is still there, underneath, and up to v0.1.27 nothing looked:
// restore, verify and drill failed on the checksum with the good copy in the bucket.
//
// So when the newest version of an object is not what was signed for, and the store keeps versions, the
// older ones are read. The one that is used is the one that holds what was signed for: an artifact by
// the checksum in the signed manifest, and a manifest or a drill report by its own signature and the
// moment in its name. When it was written, and by whom, counts for nothing, so a version somebody
// planted is never taken for it. Without the public key there is nothing to hold a version to, and
// nobody looks.
//
// restore, verify and drill look. A backup does not. A previous manifest it cannot rely on costs it a
// full copy and nothing else, and its credential can stay as small as it is.

// WrittenOver is an object gitdr stored that something was put on top of later.
type WrittenOver struct {
	Key string `json:"key"`
	// VersionID is the version that holds what gitdr stored, as the store names it.
	VersionID string `json:"versionId"`
	// At is when the version right on top of it was written, by the store's clock. With several on top
	// of it that is the first of them. Absent when the store did not say.
	At time.Time `json:"at,omitzero"`
	// Deleted says that the version right on top of it is the marker a delete leaves, and holds nothing.
	Deleted bool `json:"deleted,omitempty"`
}

// what says what happened to the object, and when.
func (w WrittenOver) what() string {
	at := ""
	if !w.At.IsZero() {
		at = " at " + w.At.UTC().Format(time.RFC3339)
	}
	if w.Deleted {
		return "deleted" + at + ", which put a marker on top of it"
	}
	return "written over" + at
}

// finding is how verify reports it, in the form of its other failures: the key, then what is wrong.
func (w WrittenOver) finding() string {
	return fmt.Sprintf("%s: %s. What gitdr stored is still there, as version %q", w.Key, w.what(), w.VersionID)
}

// SayWrittenOver is the one line a restore or a drill prints about what it read from underneath, ""
// when there was nothing.
func SayWrittenOver(over []WrittenOver) string {
	switch len(over) {
	case 0:
		return ""
	case 1:
		return fmt.Sprintf("%s was %s. What gitdr stored was still there, as version %q, and that is what was read", over[0].Key, over[0].what(), over[0].VersionID)
	}
	var first time.Time
	for _, w := range over {
		if first.IsZero() || !w.At.IsZero() && w.At.Before(first) {
			first = w.At
		}
	}
	at := ""
	if !first.IsZero() {
		at = ", the first at " + first.UTC().Format(time.RFC3339)
	}
	return fmt.Sprintf("%d objects were written over or deleted%s. What gitdr stored was still there underneath, and that is what was read", len(over), at)
}

// underneath looks under the objects of one restore, verify or drill, and keeps what it found for the
// result. A nil one does not look.
type underneath struct {
	log *slog.Logger

	mu    sync.Mutex
	found []WrittenOver
}

// all is what was found, sorted by key.
func (u *underneath) all() []WrittenOver {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.SortedFunc(slices.Values(u.found), func(a, b WrittenOver) int { return cmp.Compare(a.Key, b.Key) })
}

// add keeps what was found, and says it in the log.
func (u *underneath) add(over ...WrittenOver) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, w := range over {
		if slices.ContainsFunc(u.found, func(o WrittenOver) bool { return o.Key == w.Key }) {
			continue
		}
		u.found = append(u.found, w)
		u.log.Warn("something was put on top of an object gitdr stored; what gitdr stored is still there, underneath",
			"key", w.Key, "version", w.VersionID, "at", w.At, "deleted", w.Deleted)
	}
}

// maxVersionsTried is how many versions of one object are read in search of what gitdr stored, the
// oldest first. gitdr writes only where nothing is stored, so what somebody puts over an object comes
// after it, and it is the first one read however many there are. One that is older was put there
// before, and deleted, for gitdr to have written at all.
const maxVersionsTried = 20

// heldVersion is one version of an object, and the one right on top of it, nil for the newest.
type heldVersion struct {
	dest.Version
	top *dest.Version
}

// over is what to say of the object at key when h turned out to be what gitdr stored: nothing when it
// is the newest.
func (h heldVersion) over(key string) []WrittenOver {
	if h.top == nil {
		return nil
	}
	return []WrittenOver{{Key: key, VersionID: h.ID, At: h.top.Written.UTC(), Deleted: h.top.Hides}}
}

// history is the versions a store holds of one object.
type history struct {
	tried []heldVersion // the oldest that can be what gitdr stored, by their size, oldest first
	older int           // how many there are under the newest, whatever their size
	more  bool          // some of those were left out of tried, for there being too many
}

// historyOf lists the versions of the object at key. fits says whether one of a size can be what gitdr
// stored.
func historyOf(ctx context.Context, store dest.VersionReader, key string, fits func(size int64) bool) (history, error) {
	var h history
	var top *dest.Version
	for v, err := range store.Versions(ctx, key) {
		if err != nil {
			return history{}, err
		}
		if !v.Hides {
			if top != nil {
				h.older++
			}
			if fits(v.Size) {
				h.tried = append(h.tried, heldVersion{v, top})
			}
			if len(h.tried) > maxVersionsTried {
				h.more = h.more || h.tried[0].top != nil
				h.tried = h.tried[1:]
			}
		}
		top = &v
	}
	slices.Reverse(h.tried)
	return h, nil
}

// artifact looks among the older versions of the object at a.Key for what the signed manifest records,
// a, when the newest is not that. read reads a version and returns its SHA-256.
//
// It returns nil when none is it. The error then is why, to go beside what was wrong with the newest,
// and is nil when there was nowhere to look.
func (u *underneath) artifact(ctx context.Context, d dest.Destination, a ArtifactInfo, read func(io.Reader) (string, error)) (*WrittenOver, error) {
	store, ok := d.(dest.VersionReader)
	if u == nil || !ok || ctx.Err() != nil {
		return nil, nil
	}
	h, err := historyOf(ctx, store, a.Key, func(size int64) bool { return a.Size <= 0 || size == a.Size })
	if err != nil {
		return nil, fmt.Errorf("older versions of it could not be looked for: %w", err)
	}
	var unread error
	for _, v := range h.tried {
		if v.top == nil {
			continue // the newest, which was read
		}
		sum, err := readVersion(ctx, store, a.Key, v.ID, read)
		if err != nil {
			unread = cmp.Or(unread, err)
			continue
		}
		if strings.EqualFold(sum, a.SHA256) {
			over := v.over(a.Key)
			u.add(over...)
			return &over[0], nil
		}
	}
	return nil, h.without("it", unread)
}

// signed looks among the versions of the document at key and of the signature beside it for the two
// that accept takes together, when the newest ones are not it. Either of them can have been written
// over, or both. It returns nil when there are none, with an error as artifact's.
func (u *underneath) signed(ctx context.Context, d dest.Destination, key string, limit int64, accept func(doc, sig []byte) error) ([]byte, error) {
	store, ok := d.(dest.VersionReader)
	if u == nil || !ok || ctx.Err() != nil {
		return nil, nil
	}
	sigKey := key + ".sig"
	docs, err := historyOf(ctx, store, key, func(size int64) bool { return size <= limit })
	if err != nil {
		return nil, fmt.Errorf("older versions of it could not be looked for: %w", err)
	}
	sigs, err := historyOf(ctx, store, sigKey, func(size int64) bool { return size <= maxSignatureBytes })
	if err != nil {
		return nil, fmt.Errorf("older versions of its signature could not be looked for: %w", err)
	}
	both := history{older: docs.older + sigs.older, more: docs.more || sigs.more}
	if both.older == 0 {
		return nil, nil // the newest of each is all there is, and they were read
	}
	whole := func(limit int64) func(io.Reader) ([]byte, error) {
		return func(r io.Reader) ([]byte, error) { return io.ReadAll(noMoreThan(r, limit)) }
	}
	var unread error
	signatures := make([][]byte, len(sigs.tried)) // nil for one that could not be read
	for i, v := range sigs.tried {
		sig, err := readVersion(ctx, store, sigKey, v.ID, whole(maxSignatureBytes))
		if err != nil {
			unread = cmp.Or(unread, err)
			continue
		}
		signatures[i] = sig
	}
	for _, v := range docs.tried {
		doc, err := readVersion(ctx, store, key, v.ID, whole(limit))
		if err != nil {
			unread = cmp.Or(unread, err)
			continue
		}
		for i, sig := range signatures {
			// The newest of both is what the caller read. If it holds now, then reading it failed for a
			// moment, and nothing was written over.
			if sig == nil || v.top == nil && sigs.tried[i].top == nil {
				continue
			}
			if accept(doc, sig) == nil {
				u.add(append(v.over(key), sigs.tried[i].over(sigKey)...)...)
				return doc, nil
			}
		}
	}
	return nil, both.without("it and its signature", unread)
}

// manifest is signed for the run-manifest at key, by the checks loadManifest has. Without a public key
// nothing says which version is the one.
func (u *underneath) manifest(ctx context.Context, d dest.Destination, pub ed25519.PublicKey, key string) ([]byte, error) {
	if pub == nil {
		return nil, nil
	}
	return u.signed(ctx, d, key, maxManifestBytes, func(doc, sig []byte) error {
		if err := signatureHolds(pub, doc, sig); err != nil {
			return err
		}
		_, err := manifestEntriesIn(doc, key, func(RepoEntry) {})
		return err
	})
}

// without is why none of the older versions of an object is what gitdr stored, nil when it has none.
func (h history) without(object string, unread error) error {
	switch {
	case unread != nil:
		return fmt.Errorf("an older version of it could not be read: %w", unread)
	case h.more:
		return fmt.Errorf("what gitdr stored is not among the oldest %d of the %d older versions of %s", maxVersionsTried, h.older, object)
	case h.older > 0:
		return fmt.Errorf("what gitdr stored is not among the older versions of %s (%d)", object, h.older)
	}
	return nil
}

// readVersion opens one version of the object at key and hands it to read.
func readVersion[T any](ctx context.Context, store dest.VersionReader, key, id string, read func(io.Reader) (T, error)) (T, error) {
	rc, err := store.GetVersion(ctx, key, id)
	if err != nil {
		var none T
		return none, err
	}
	defer func() { _ = rc.Close() }()
	return read(rc)
}

// besides is err with why looking underneath did not help, when there is something to say of it.
func besides(err, why error) error {
	if why == nil {
		return err
	}
	return fmt.Errorf("%w; %w", err, why)
}

// noMoreThan is r, which fails with an *objectTooLarge once it has given more than size bytes: what
// somebody put over an object can be of any size. A size of zero is one nobody recorded, as for the
// copies engines before v0.1.21 made in Azure, and is no limit.
func noMoreThan(r io.Reader, size int64) io.Reader {
	if size <= 0 {
		return r
	}
	return &boundedReader{r: r, size: size, left: size}
}

type boundedReader struct {
	r          io.Reader
	size, left int64
}

func (b *boundedReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if b.left -= int64(n); b.left < 0 {
		return 0, &objectTooLarge{limit: b.size}
	}
	return n, err
}

// signatureHolds is nil when sig is the base64 of pub's signature over exactly doc.
func signatureHolds(pub ed25519.PublicKey, doc, sig []byte) error {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sig)))
	if err != nil {
		return err
	}
	return crypto.Verify(pub, doc, raw)
}

// misnamed reports whether the document at key is named for another moment than the one it records.
//
// gitdr names a manifest and a drill report for the second it finished, and a signature covers a
// document and not the place it is stored. So an older one, put with its signature over a newer one,
// verifies, and says what was true another night. Only a name of gitdr's own form is held to this, and
// only a document that records when it finished, which all of them do.
func misnamed(key, suffix string, finished time.Time) bool {
	stamp, ok := strings.CutSuffix(path.Base(key), suffix)
	if !ok || finished.IsZero() {
		return false
	}
	_, err := time.Parse(manifestStamp, stamp)
	return err == nil && stamp != finished.UTC().Format(manifestStamp)
}
