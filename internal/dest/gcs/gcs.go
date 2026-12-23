// Package gcs implements the create-only Destination for Google Cloud Storage. WORM is
// a locked bucket retention policy (Bucket Lock); writes are create-only and inherit
// it. Auth uses Application Default Credentials. There is no delete path.
package gcs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/storage"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"

	"gitdr.io/gitdr/internal/dest"
)

// Options configures the GCS backend. Credentials come from ADC (not set here).
type Options struct {
	Bucket   string
	Endpoint string // empty = real GCS; set for an emulator, e.g. http://host:4443/storage/v1/
}

// Backend is a create-only GCS Destination.
type Backend struct {
	client   *storage.Client
	bucket   *storage.BucketHandle
	name     string
	endpoint string // Options.Endpoint, for LimitResponses to make the client again
	logger   *slog.Logger
	listing  dest.ListingBounds // 0, gitdr's own, except in a test
}

var _ dest.Destination = (*Backend)(nil)

// New builds a GCS backend using ADC (or no auth when pointed at an emulator endpoint).
func New(ctx context.Context, opts Options, logger *slog.Logger) (*Backend, error) {
	if strings.TrimSpace(opts.Bucket) == "" {
		return nil, errors.New("gcs: bucket is required")
	}
	client, err := storage.NewClient(ctx, clientOptions(opts.Endpoint)...)
	if err != nil {
		return nil, fmt.Errorf("gcs: new client: %w", err)
	}
	b := newBackend(client, opts.Bucket, logger)
	b.endpoint = opts.Endpoint
	return b, nil
}

// clientOptions are what the library's client is made with: nothing for Cloud Storage itself, so that
// it finds its credentials by its own default chain, and an endpoint without authentication otherwise.
func clientOptions(endpoint string) []option.ClientOption {
	if endpoint == "" {
		return nil
	}
	return []option.ClientOption{option.WithEndpoint(endpoint), option.WithoutAuthentication()}
}

func newBackend(client *storage.Client, bucket string, logger *slog.Logger) *Backend {
	if logger == nil {
		logger = slog.Default()
	}
	return &Backend{client: client, bucket: client.Bucket(bucket), name: bucket, logger: logger}
}

// VerifyWorm requires a locked bucket retention policy. An unlocked or absent policy is
// reported as not-locked so the operator can override.
func (b *Backend) VerifyWorm(ctx context.Context) (dest.WormStatus, error) {
	attrs, err := b.bucket.Attrs(ctx)
	if err != nil {
		return dest.WormStatus{}, fmt.Errorf("gcs: bucket attrs: %w", err)
	}
	return verdictFromPolicy(attrs.RetentionPolicy), nil
}

// verdictFromPolicy decides from the bucket's retention policy as Cloud Storage reported it, and
// says it in the words Azure's check uses: "bucket retention policy Locked, 30 days". Up to v0.1.20
// it said "bucket retention 720h0m0s, locked=true".
//
//	immutable      a locked policy, with its period
//	not-immutable  no policy, or an unlocked one
//	unknown        a locked policy with no period. Cloud Storage keeps every period above 0
//	               seconds, so an answer without one has left the question out.
func verdictFromPolicy(rp *storage.RetentionPolicy) dest.WormStatus {
	switch {
	case rp == nil:
		// The native API answered and said there is no policy. An earned negative.
		return dest.WormStatus{
			Verdict: dest.VerdictNotImmutable,
			Details: "no bucket retention policy",
		}
	case !rp.IsLocked:
		// An unlocked retention policy is also an earned negative, and the distinction matters:
		// the bucket has a retention period and the project owner can shorten or remove it, so
		// nothing here is enforced against the person most likely to be compromised.
		//
		// Its period is still reported. It is what holds the copies today, and it can only shorten
		// how long a skip relies on one.
		details := "bucket retention policy Unlocked"
		if rp.RetentionPeriod > 0 {
			details += ", " + periodWords(rp.RetentionPeriod)
		}
		return dest.WormStatus{
			Verdict: dest.VerdictNotImmutable,
			Period:  rp.RetentionPeriod,
			Mode:    "RETENTION",
			Details: details + "; an unlocked policy can be shortened or removed",
		}
	case rp.RetentionPeriod <= 0:
		return dest.WormStatus{
			Verdict: dest.VerdictUnknown,
			Mode:    "RETENTION",
			Details: "bucket retention policy Locked, with no retention period reported",
		}
	default:
		return dest.WormStatus{
			Verdict: dest.VerdictImmutable,
			Period:  rp.RetentionPeriod,
			Mode:    "RETENTION",
			Details: "bucket retention policy Locked, " + periodWords(rp.RetentionPeriod),
		}
	}
}

// periodWords says a retention period the way it was most likely set. Days, quarters of a day
// included, because Google counts a year as 365.25 days; below a day, or off a quarter, the largest
// unit that divides it.
func periodWords(d time.Duration) string {
	const day = 24 * time.Hour
	switch {
	case d == day:
		return "1 day"
	case d > day && d%(day/4) == 0:
		quarters := int64(d / (day / 4))
		return strconv.FormatInt(quarters/4, 10) + [...]string{"", ".25", ".5", ".75"}[quarters%4] + " days"
	case d%time.Hour == 0:
		return count(int64(d/time.Hour), "hour")
	case d%time.Minute == 0:
		return count(int64(d/time.Minute), "minute")
	default:
		return count(int64(d/time.Second), "second")
	}
}

func count(n int64, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return strconv.FormatInt(n, 10) + " " + unit + "s"
}

// PutImmutable creates key. Create-only via the DoesNotExist precondition; immutability
// is enforced by the bucket's locked retention policy. Never overwrites, never deletes.
//
// Only a stream of exactly size bytes is committed, and only Close commits it. Close ends the
// writer's pipe with io.EOF, and on that end the library's upload sends what it has read as the
// whole object: one request below its 16 MiB chunk, and the last chunk of a resumable session from
// there up. So Close comes only after the stream has ended at size. On any error the upload is
// abandoned instead, by cancelling the context the writer was made with, which is how the library
// says to stop writing without saving the data. The writer then closes its pipe with the
// context's error, so the upload never reads an end and sends nothing that ends the object, and a
// request in flight is stopped. Close is not called after the cancel either: it would close the
// same pipe with io.EOF, and the upload reads whichever close came first. Nothing is sent to delete
// or cancel anything. A request that never completed is no object, nor is a resumable session that
// never got its last chunk, which Google expires a week after it began.
//
// From the pinned sources. cloud.google.com/go/storage v1.68.0: storage.go, lines 1269-1270 and
// 1280-1281 (NewWriter: no object until Close, and cancel to stop without saving); writer.go,
// lines 398-437 (Close) and 522-547 (the cancel closes the pipe with its error, and
// CloseWithError is deprecated for it); http_client.go, lines 1123-1131 and 1164-1250 (the pipe,
// and the upload that reads it under the same context). google.golang.org/api v0.298.0:
// internal/gensupport/media.go, lines 121-133, and resumable.go, lines 304-310 (the object is
// ended only on io.EOF itself).
//
// Up to v0.1.21 size was not read. A stream that ended short or ran long was stored as it was and
// reported written, and a failed read was followed by Close, which committed what had been read.
// Writes are create-only, so in a locked bucket either left an object that was not the artifact,
// held for the bucket's period, at a key no copy could be written to again that day.
func (b *Backend) PutImmutable(ctx context.Context, key string, r io.Reader, size int64, _ dest.Retention) (dest.PutResult, error) {
	if size < 0 {
		return dest.PutResult{}, fmt.Errorf("gcs: put %q: a size of %d bytes is not a length", key, size)
	}
	upload, abandon := context.WithCancel(ctx)
	defer abandon()
	w := b.bucket.Object(key).If(storage.Conditions{DoesNotExist: true}).NewWriter(upload)
	sent := &exactReader{r: r, size: size}
	_, err := io.Copy(w, sent)
	// Unreachable while io.Copy ends without an error only on the io.EOF exactReader gives at size.
	// It stays because Close, below, commits, and this is the last place to refuse.
	if err == nil && sent.n != size {
		err = fmt.Errorf("%d bytes were read, and the artifact is %d", sent.n, size)
	}
	if err != nil {
		abandon()
		return dest.PutResult{}, fmt.Errorf("gcs: put %q: %w", key, err)
	}
	if err := w.Close(); err != nil {
		return dest.PutResult{}, fmt.Errorf("gcs: put %q: %w", key, err)
	}
	a := w.Attrs()
	return dest.PutResult{Key: key, ETag: a.Etag, Size: a.Size, RetainUntil: a.RetentionExpirationTime}, nil
}

// exactReader passes r on as the artifact of size bytes it is meant to be, and counts what it
// passes. PutImmutable commits only when io.Copy ends without an error, which io.Copy does only
// when its source says io.EOF, so this says io.EOF only where r ends at exactly size. It says
// io.EOF itself there, as io.Copy compares it, when r's end came wrapped in another error. A
// stream that ends sooner, or has a byte past size, ends in an error that is no end, and the
// upload is abandoned with nothing committed.
//
// Nothing past size is passed on. To know that r ends there, it reads one byte more. io.Copy reads
// it from one goroutine.
type exactReader struct {
	r    io.Reader
	size int64
	n    int64
	err  error // how the stream ended, given again to every read after it
}

func (e *exactReader) Read(p []byte) (int, error) {
	if e.err != nil || len(p) == 0 {
		return 0, e.err
	}
	if e.n == e.size {
		var past [1]byte
		k, err := e.r.Read(past[:])
		switch {
		case k > 0:
			e.err = fmt.Errorf("the stream holds more than the artifact's %d bytes", e.size)
		case err == nil:
			return 0, nil
		case errors.Is(err, io.EOF):
			e.err = io.EOF
		default:
			e.err = err
		}
		return 0, e.err
	}
	if rest := e.size - e.n; int64(len(p)) > rest {
		p = p[:rest]
	}
	k, err := e.r.Read(p)
	e.n += int64(k)
	if errors.Is(err, io.EOF) {
		err = io.EOF
		if e.n < e.size {
			err = fmt.Errorf("the stream ended after %d of the artifact's %d bytes", e.n, e.size)
		}
	}
	e.err = err
	return k, err
}

// List returns objects under prefix (read-only). A listing past dest.Listing's bounds is an error, and
// never the part of it that was read.
func (b *Backend) List(ctx context.Context, prefix string) ([]dest.Object, error) {
	found := dest.Listing{Most: b.listing}
	it := b.bucket.Objects(ctx, &storage.Query{Prefix: prefix})
	for {
		attrs, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("gcs: list %q: %w", prefix, err)
		}
		written := attrs.Created
		if written.IsZero() {
			written = attrs.Updated
		}
		if err := found.Add(dest.Object{Key: attrs.Name, Size: attrs.Size, LastModified: written}); err != nil {
			return nil, fmt.Errorf("gcs: list %q: %w", prefix, err)
		}
	}
	return found.Objects, nil
}

// ListPage lists at most limit objects under prefix from the first page of a listing (read-only),
// and says whether the store reported more. A page that holds limit objects is one request. The
// library asks again when a page comes back short of limit with a continuation token, an empty
// page included, and nothing here can stop that loop.
func (b *Backend) ListPage(ctx context.Context, prefix string, limit int) ([]dest.Object, bool, error) {
	if limit < 1 {
		return nil, false, fmt.Errorf("gcs: list %q: a page holds at least 1 object, not %d", prefix, limit)
	}
	q := &storage.Query{Prefix: prefix}
	if err := q.SetAttrSelection([]string{"Name", "Size"}); err != nil {
		return nil, false, fmt.Errorf("gcs: list %q: %w", prefix, err)
	}
	var page []*storage.ObjectAttrs
	next, err := iterator.NewPager(b.bucket.Objects(ctx, q), limit, "").NextPage(&page)
	if err != nil {
		return nil, false, fmt.Errorf("gcs: list %q: %w", prefix, err)
	}
	objs := make([]dest.Object, 0, len(page))
	for _, attrs := range page {
		objs = append(objs, dest.Object{Key: attrs.Name, Size: attrs.Size})
	}
	return objs, next != "", nil
}

// Get opens key for reading (read-only). Caller closes the reader.
func (b *Backend) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	rc, err := b.bucket.Object(key).NewReader(ctx)
	if err != nil {
		return nil, fmt.Errorf("gcs: get %q: %w", key, err)
	}
	return rc, nil
}

// ObserveRetention asks Cloud Storage what retention is on an object gitdr wrote.
//
// The native backend is the one case where the write itself already answers this - PutImmutable
// records `RetentionExpirationTime` off the returned attributes - so this re-reads the object
// rather than trusting a value carried from the write, which is the whole point of the check.
//
// `RetentionExpirationTime` is the bucket retention policy's expiry for this object. A zero value
// from a successful read is the store answering "nothing holds this object", which is an earned
// negative. A failed read says nothing and must not be read as one.
func (b *Backend) ObserveRetention(ctx context.Context, key string) (dest.RetentionObservation, time.Time, error) {
	attrs, err := b.bucket.Object(key).Attrs(ctx)
	if err != nil {
		return dest.RetentionNotChecked, time.Time{}, fmt.Errorf("gcs: attrs %q: %w", key, err)
	}
	if attrs.RetentionExpirationTime.IsZero() {
		return dest.RetentionAbsent, time.Time{}, nil
	}
	return dest.RetentionPresent, attrs.RetentionExpirationTime.UTC(), nil
}
