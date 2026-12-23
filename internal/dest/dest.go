// Package dest defines the create-only Destination interface implemented by every
// storage backend (S3 and S3-compatible; GCS and Azure later).
//
// Invariant: no Delete/Remove/Overwrite method, anywhere, backups are append-only by
// construction. Runtime immutability is enforced by the WORM gate (VerifyWorm) and by
// object-lock retention on every write.
package dest

import (
	"context"
	"errors"
	"io"
	"iter"
	"regexp"
	"time"
)

// RetentionMode is the object-lock mode requested for an immutable write.
type RetentionMode string

const (
	// RetentionCompliance is true WORM: not even the root account can shorten
	// retention or delete the object before it expires. This is the gitdr default.
	RetentionCompliance RetentionMode = "COMPLIANCE"
	// RetentionGovernance allows sufficiently privileged identities to bypass
	// retention. Weaker; offered only because some buckets are provisioned this way.
	RetentionGovernance RetentionMode = "GOVERNANCE"
)

// Retention describes how long a written object must remain immutable.
type Retention struct {
	Mode  RetentionMode // COMPLIANCE (default) or GOVERNANCE
	Until time.Time     // retain-until timestamp (UTC)
}

// WormStatus reports a destination's immutability configuration as observed by the
// preflight gate.
// WormVerdict is what gitdr was able to determine about a destination's immutability.
//
// Three answers and not two, because the store can refuse the question. Before this existed
// there were two booleans, so a store that could not answer was recorded as one that had
// answered no — a definite negative claim gitdr had not earned. Google's S3 surface is the
// case that made it visible: it implements the lock call but reports Object Retention Lock,
// so a bucket protected by a locked Bucket Lock policy answers exactly like an open one.
//
// The distinction is not about a provider. It is about what the protocol said: a store that
// answers has earned its negative, and a store that refuses has told us nothing.
type WormVerdict string

const (
	// VerdictUnknown is the zero value, on purpose. A backend that returns a WormStatus
	// without setting a verdict claims nothing, fails closed under --require-worm, and is
	// sent no retention. The other choice — zero meaning confirmed-absent — makes a
	// forgetful backend state exactly the unearned negative this type exists to prevent.
	VerdictUnknown WormVerdict = ""
	// VerdictImmutable: the store answered, and what it described is enforced.
	VerdictImmutable WormVerdict = "immutable"
	// VerdictNotImmutable: the store answered, and said it locks nothing. Earned, and worth
	// saying loudly — it is one of the most useful warnings this tool prints.
	VerdictNotImmutable WormVerdict = "not-immutable"
)

// Wire is the value written to the manifest. Never empty: an omitted field on a v4 manifest
// would tell a reader "an engine too old to say", which is a different answer from "the engine
// said it cannot tell" and a lie about the producer.
func (v WormVerdict) Wire() string {
	if v == VerdictUnknown {
		return "unknown"
	}
	return string(v)
}

// Immutable reports whether the destination was confirmed immutable. It is the only condition
// under which retention headers are sent and the only one --require-worm accepts.
func (v WormVerdict) Immutable() bool { return v == VerdictImmutable }

type WormStatus struct {
	// Period is how long the store's own policy holds every object, when the store said: a GCS
	// bucket's retention period, or an Azure container's immutability period as Resource Manager
	// reports it. Zero when it did not say, and always on S3, where gitdr locks each object itself
	// for the configured days. A skip never relies on a copy past a third of the shorter of the two.
	//
	// It comes first, with Verdict's comment below it, so gofmt aligns it with no other field and
	// a change to the fields below cannot realign it.
	Period time.Duration
	// Verdict replaces the Enabled/Locked pair. Two booleans that had to agree could express
	// a state neither of them meant, and nothing outside a test ever read Enabled.
	Verdict WormVerdict
	Mode    string // observed default mode, if any (e.g. "COMPLIANCE")
	// Details is a sentence for logs, the manifest and `gitdr doctor`. gitdr writes it: a token
	// the store sent, such as an error code, goes in only through ShapedCode.
	Details string
	// Refusal is the error the store answered with when it declined the question, the one behind
	// an unknown verdict, and nil otherwise. It carries the store's own words, so it goes to a log
	// and never into a manifest or onto stdout. `gitdr doctor` reads its error code from it.
	Refusal error
}

// UnnamedCode is what ShapedCode returns for a code that does not have the shape of one.
const UnnamedCode = "unnamed"

// ErrNotStorageAPI is what a backend returns for an answer that is not its store's API at all: a
// web page, an empty body, another call's document. It is no answer, and never a store's no.
var ErrNotStorageAPI = errors.New("the endpoint did not answer as the storage API does")

// ErrNoSuchBucket marks the Refusal behind an unknown verdict when the store said the bucket itself
// does not exist, and the store's own error stays inside it. That is not a WORM question: there is
// nothing to lock and nothing to write into. So a backup stops before it copies anything, and
// doctor fails the check, worm.require or not.
var ErrNoSuchBucket = errors.New("the bucket does not exist")

// ErrNoCredentials marks a failure to get a credential at all: the SDK's default chain found none,
// or could not turn what it found into one, because a file could not be read, or the identity
// service could not be reached or answered with something other than a refusal. A refusal is an
// IdentityRefusedError. No request reached the store, so it is neither the store's answer nor an
// endpoint that is not the storage API. The SDK's own error stays inside it, for the log.
var ErrNoCredentials = errors.New("no credential could be obtained")

// The shape of an error code: a letter, then up to 63 letters, digits and dots. S3, Azure and
// Cloud Storage name their errors with single words of this shape (AccessDenied,
// ObjectLockConfigurationNotFoundError, AuthorizationFailed, notFound).
var codeShape = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9.]{0,63}$`)

// ShapedCode returns code when it has the shape of an error code, and UnnamedCode otherwise.
//
// A store's error code is text the store wrote, and it reaches a log, a signed manifest and the
// document `gitdr doctor` prints. Shaped like this it can name a condition and nothing more: no
// sentence, markup, URL or terminal escape fits in it.
func ShapedCode(code string) string {
	if codeShape.MatchString(code) {
		return code
	}
	return UnnamedCode
}

// PutResult describes the outcome of a successful immutable write.
type PutResult struct {
	Key         string    `json:"key"`
	ETag        string    `json:"etag,omitempty"`
	VersionID   string    `json:"versionId,omitempty"`
	Size        int64     `json:"size"`
	SHA256      string    `json:"sha256,omitempty"`
	RetainUntil time.Time `json:"retainUntil"`
	// RetainMode is the lock mode RetainUntil holds under, on a store that has modes (S3 Object
	// Lock). Empty when there is no RetainUntil.
	RetainMode RetentionMode `json:"retainMode,omitempty"`
}

// Object is a stored object as seen when listing a prefix (read-only).
type Object struct {
	Key  string
	Size int64
	// LastModified is when the store says the object was written, by the store's clock: S3's
	// LastModified, GCS's creation time, Azure's creation time. Zero when the store did not say.
	// The objects gitdr writes are never written twice, so for them it is the time of the one
	// write.
	LastModified time.Time
}

// Destination is the create-only storage interface. Its entire write surface is one
// method (PutImmutable); every other method is read-only. There is intentionally no
// delete/overwrite operation, see the package-level invariant.
type Destination interface {
	// VerifyWorm probes the destination's immutability configuration. The pipeline
	// calls this before writing: if immutability isn't confirmed (WormStatus.Locked)
	// it warns and proceeds, unless worm.require is set, in which case it fails closed.
	VerifyWorm(ctx context.Context) (WormStatus, error)

	// PutImmutable creates an object at key with object-lock retention applied. It is
	// create-only: implementations MUST refuse to overwrite an existing key
	// (fail-closed) and MUST never delete. size is the exact content length; r is
	// streamed to storage.
	PutImmutable(ctx context.Context, key string, r io.Reader, size int64, ret Retention) (PutResult, error)

	// List returns objects under prefix. Read-only; used by restore/verify. A listing longer than any
	// real bucket's is an error (Listing), and never the part of it that was read.
	List(ctx context.Context, prefix string) ([]Object, error)

	// Get opens an object for reading. Read-only; used by restore/verify. The caller
	// closes the returned reader.
	Get(ctx context.Context, key string) (io.ReadCloser, error)
}

// PageLister is an optional interface for Destinations that can list one page of a prefix with a
// single request.
//
// List walks every page under a prefix. That is right for restore and verify, which need every
// key, and wrong for a diagnostic that needs any one object: thousands of requests on a large
// bucket, and no end at all against an endpoint that answers every page with another one.
type PageLister interface {
	// ListPage lists at most limit objects under prefix from the first page of a listing and says
	// whether the store reported more after them. It does not walk the listing: S3 and Azure send
	// one request, and the Cloud Storage library asks again only past a page that came back empty
	// with a continuation, which is a client loop this code cannot stop.
	ListPage(ctx context.Context, prefix string, limit int) (objs []Object, more bool, err error)
}

// Version is one of the versions a store holds of an object.
type Version struct {
	ID   string
	Size int64
	// Written is when the store says this version was put there, by the store's clock. Zero when it
	// did not say.
	Written time.Time
	// Hides says that this version holds no bytes: a delete left it on top, and a read of the key
	// then finds nothing (S3's delete marker). The versions under it are still there.
	Hides bool
}

// VersionReader is an optional interface for Destinations whose store can keep the versions of an
// object that something else was put on top of later.
//
// gitdr writes a key once, and that binds gitdr alone. Whoever else can write to the bucket can put
// another version on top of an object. An object lock holds the version it was put on, and Get reads
// the newest, so this is how a read gets to the one underneath. It reads, like everything here but
// PutImmutable, and it is no second way to write.
type VersionReader interface {
	// Versions lists the versions the store holds of the object at key, and of no other object,
	// newest first: the first is the one Get reads. An error is the last thing it gives. When the
	// store refused, the error names the permission that listing takes.
	Versions(ctx context.Context, key string) iter.Seq2[Version, error]

	// GetVersion opens one version of the object at key for reading. The caller closes the returned
	// reader. When the store refused, the error names the permission that reading takes.
	GetVersion(ctx context.Context, key, id string) (io.ReadCloser, error)
}

// RetentionObservation is what a store said about one object's retention, after it was written.
//
// Three answers and not two, for the same reason WormVerdict has three: a store that refuses the
// question has told us nothing, and recording that as "no retention" is a definite negative gitdr
// has not earned. On S3 the refusal is the common case rather than the exotic one - the lock
// headers on a HEAD, and `?retention` itself, both need `s3:GetObjectRetention`, and this
// product's own advice is to scope destination credentials create/put-only.
type RetentionObservation string

const (
	// RetentionPresent means the store returned a retention for the object gitdr wrote.
	RetentionPresent RetentionObservation = "present"
	// RetentionAbsent means the store implements the question and said this object holds
	// nothing. An earned negative: the write was accepted and the retention was not applied.
	RetentionAbsent RetentionObservation = "absent"
	// RetentionNotChecked means nobody asked, or the store would not answer. The safe zero
	// value, and never a downgrade.
	RetentionNotChecked RetentionObservation = "not-checked"
)

// RetentionObserver is an optional interface for Destinations that can be asked what retention
// actually landed on an object they wrote.
//
// Optional, so Destination stays at four methods and a backend that cannot answer declines
// honestly rather than inventing one. The pipeline asserts for it and records
// RetentionNotChecked when it is absent.
//
// This exists because `artifacts[].retainUntil` was not the same fact on every backend. GCS
// records what the write returned; S3 records what gitdr asked for, because PutObject returns no
// object-lock headers at all. Both went into a signed manifest, so on S3 the document named a
// retain-until date that nothing had confirmed - and if a store accepted the write and ignored
// the lock headers, that date was signed and wrong.
type RetentionObserver interface {
	// ObserveRetention asks the store what retention is on key. It is read-only, and it must
	// distinguish "the store said none" from "the store would not say": an error the caller
	// cannot classify is RetentionNotChecked, never RetentionAbsent.
	ObserveRetention(ctx context.Context, key string) (RetentionObservation, time.Time, error)
}
