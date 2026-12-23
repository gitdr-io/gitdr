package s3_test

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	smithy "github.com/aws/smithy-go"

	"gitdr.io/gitdr/internal/dest"
	s3backend "gitdr.io/gitdr/internal/dest/s3"
)

// What gitdr does with a storage that misbehaves, and beside it what it does with an honest one that
// looks like it from a distance: slow, large, or long in what it says.

const aKey = "github.com/octo/hello/2026-10-03/hello.bundle"

// storage serves h over TLS. h falls silent by calling the function it is given, which returns once
// the test is over.
func storage(t *testing.T, http2 bool, h func(w http.ResponseWriter, r *http.Request, silence func())) *httptest.Server {
	t.Helper()
	over := make(chan struct{})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.ProtoMajor == 2) != http2 {
			t.Errorf("the request came over HTTP/%d", r.ProtoMajor)
		}
		h(w, r, func() { <-over })
	}))
	srv.EnableHTTP2 = http2
	srv.StartTLS()
	t.Cleanup(func() { close(over); srv.Close() })
	return srv
}

// within is call's error, and fails the test when call has not returned after d.
func within(t *testing.T, d time.Duration, call func(ctx context.Context) error) error {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	done := make(chan error, 1)
	go func() { done <- call(ctx) }()
	select {
	case err := <-done:
		return err
	case <-time.After(d):
		stop()
		<-done
		t.Fatalf("still waiting after %s", d)
		return nil
	}
}

type storageCall func(ctx context.Context, b *s3backend.Backend) error

func list(ctx context.Context, b *s3backend.Backend) error {
	_, err := b.List(ctx, "github.com/")
	return err
}

func read(ctx context.Context, b *s3backend.Backend) error {
	rc, err := b.Get(ctx, aKey)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	_, err = io.Copy(io.Discard, rc)
	return err
}

func write(size int) storageCall {
	return func(ctx context.Context, b *s3backend.Backend) error {
		_, err := b.PutImmutable(ctx, aKey, bytes.NewReader(make([]byte, size)), int64(size), dest.Retention{})
		return err
	}
}

// restOfTheStorage answers what the calls above ask besides the request a test is about: nothing is at
// the key, and an upload in parts starts and takes them.
func restOfTheStorage(w http.ResponseWriter, r *http.Request) {
	switch q := r.URL.Query(); {
	case r.Method == http.MethodHead:
		w.WriteHeader(http.StatusNotFound)
	case q.Has("uploads"):
		_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><UploadId>u</UploadId></InitiateMultipartUploadResult>`)
	case q.Has("partNumber"):
		w.Header().Set("ETag", `"part"`)
	}
}

// flushed sends s and what came before it on its way.
func flushed(w http.ResponseWriter, s string) {
	_, _ = io.WriteString(w, s)
	_ = http.NewResponseController(w).Flush()
}

const (
	isList     = "GET list-type"
	isRead     = "GET x-id"
	isWrite    = "PUT x-id"
	isComplete = "POST uploadId"
)

// asks reports whether r is the request what names, by its method and a parameter it carries.
func asks(r *http.Request, what string) bool {
	method, param, _ := strings.Cut(what, " ")
	return r.Method == method && r.URL.Query().Has(param) && !r.URL.Query().Has("partNumber")
}

// A storage that takes a request and never answers it, or stops in the middle of its answer, used to
// hold a run until somebody stopped it. Each case leaves every wait but one at its minutes, so the one
// it names is the one that ended the call.
func TestAStorageThatGoesSilentIsGivenUpOn(t *testing.T) {
	const wait = 200 * time.Millisecond
	parts := s3backend.Options{MultipartThreshold: 5 * mib, PartSize: 5 * mib}
	for _, tc := range []struct {
		name   string
		opts   s3backend.Options
		waits  s3backend.Timeouts
		http2  bool
		silent string // the request that is not answered
		begins string // what is sent of its answer first
		call   storageCall
		sent   int32 // how often that request is sent
	}{
		{name: "a listing", waits: s3backend.Timeouts{Answer: wait}, silent: isList, call: list, sent: 3},
		{name: "a listing over HTTP/2", waits: s3backend.Timeouts{Answer: wait}, http2: true, silent: isList, call: list, sent: 3},
		{name: "a listing, half way", waits: s3backend.Timeouts{Answer: wait}, silent: isList, begins: `<ListBucketResult><Contents>`, call: list, sent: 3},
		{name: "an object", waits: s3backend.Timeouts{Answer: wait}, silent: isRead, call: read, sent: 3},
		{name: "an object, half way", waits: s3backend.Timeouts{Object: wait}, silent: isRead, begins: "half a bundle", call: read, sent: 1},
		{name: "an object, half way over HTTP/2", waits: s3backend.Timeouts{Object: wait}, http2: true, silent: isRead, begins: "half a bundle", call: read, sent: 1},
		{name: "a write", waits: s3backend.Timeouts{Answer: wait}, silent: isWrite, call: write(1000), sent: 3},
		{name: "a write, to its own deadline", waits: s3backend.Timeouts{Put: 5 * wait}, silent: isWrite, call: write(1000), sent: 1},
		{name: "a large write", opts: s3backend.Options{PartSize: 5 * mib}, waits: s3backend.Timeouts{Commit: wait}, silent: isWrite, call: write(6 * mib), sent: 3},
		{name: "completing an upload", opts: parts, waits: s3backend.Timeouts{Commit: wait}, silent: isComplete, call: write(6 * mib), sent: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent atomic.Int32
			srv := storage(t, tc.http2, func(w http.ResponseWriter, r *http.Request, silence func()) {
				silent := asks(r, tc.silent)
				if silent {
					sent.Add(1)
				}
				_, _ = io.Copy(io.Discard, r.Body)
				if !silent {
					restOfTheStorage(w, r)
					return
				}
				if tc.begins != "" {
					flushed(w, tc.begins)
				}
				silence()
			})
			tc.opts.Timeouts = tc.waits
			b := newBackendWith(t, srv, tc.opts)

			err := within(t, 5*time.Second, func(ctx context.Context) error { return tc.call(ctx, b) })
			var timedOut net.Error
			if !errors.As(err, &timedOut) || !timedOut.Timeout() {
				t.Errorf("err = %v, want one that says it timed out", err)
			}
			if got := sent.Load(); got != tc.sent {
				t.Errorf("the request was sent %d times, want %d", got, tc.sent)
			}
		})
	}
}

// A storage that is slow and moving is waited for, however long all of it takes, and so is one that has
// a large object to put away before it can say anything. Every case takes longer than the wait it sets.
func TestASlowStorageIsWaitedFor(t *testing.T) {
	const wait, step, steps = 500 * time.Millisecond, 100 * time.Millisecond, 10
	slowly := func(w http.ResponseWriter, s string) {
		for range steps {
			time.Sleep(step)
			flushed(w, s)
		}
	}
	const completed = `<CompleteMultipartUploadResult><ETag>"whole"</ETag></CompleteMultipartUploadResult>`
	parts := s3backend.Options{MultipartThreshold: 5 * mib, PartSize: 5 * mib}
	large := s3backend.Options{PartSize: 5 * mib}
	for _, tc := range []struct {
		name  string
		opts  s3backend.Options
		waits s3backend.Timeouts
		slow  string
		h     http.HandlerFunc
		call  storageCall
	}{
		{"a listing that comes in pieces", s3backend.Options{}, s3backend.Timeouts{Answer: wait}, isList, func(w http.ResponseWriter, _ *http.Request) {
			flushed(w, `<ListBucketResult>`)
			slowly(w, `<Contents><Key>k</Key></Contents>`)
			_, _ = io.WriteString(w, `</ListBucketResult>`)
		}, list},
		{"an object that comes in pieces", s3backend.Options{}, s3backend.Timeouts{Answer: wait, Object: wait}, isRead, func(w http.ResponseWriter, _ *http.Request) {
			slowly(w, "a piece of the bundle")
		}, read},
		{"an object gitdr is slow to read", s3backend.Options{}, s3backend.Timeouts{Object: wait}, isRead, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(make([]byte, 100))
		}, func(ctx context.Context, b *s3backend.Backend) error {
			rc, err := b.Get(ctx, aKey)
			if err != nil {
				return err
			}
			defer func() { _ = rc.Close() }()
			for p := make([]byte, 50); err == nil; _, err = rc.Read(p) {
				time.Sleep(wait + step)
			}
			if err == io.EOF {
				return nil
			}
			return err
		}},
		// The line is what is slow. The storage has nothing to answer until it has the last byte, and the
		// object is larger than what the two ends' buffers can hold for it.
		{"a write over a slow line", s3backend.Options{}, s3backend.Timeouts{Answer: wait}, isWrite, func(_ http.ResponseWriter, r *http.Request) {
			for range steps {
				time.Sleep(step)
				_, _ = io.CopyN(io.Discard, r.Body, 64<<10)
			}
			_, _ = io.Copy(io.Discard, r.Body)
		}, write(32 * mib)},
		{"a large write the storage puts away in silence", large, s3backend.Timeouts{Answer: wait}, isWrite, func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			time.Sleep(steps * step)
		}, write(6 * mib)},
		{"completing an upload as AWS does, in white space", parts, s3backend.Timeouts{Answer: wait, Commit: wait}, isComplete, func(w http.ResponseWriter, _ *http.Request) {
			slowly(w, " ")
			_, _ = io.WriteString(w, completed)
		}, write(6 * mib)},
		{"completing an upload as Ceph does, in silence", parts, s3backend.Timeouts{Answer: wait}, isComplete, func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(steps * step)
			_, _ = io.WriteString(w, completed)
		}, write(6 * mib)},
		{"completing an upload in silence, after a first word", parts, s3backend.Timeouts{Answer: wait}, isComplete, func(w http.ResponseWriter, _ *http.Request) {
			flushed(w, " ")
			time.Sleep(steps * step)
			_, _ = io.WriteString(w, completed)
		}, write(6 * mib)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked atomic.Int32
			srv := storage(t, false, func(w http.ResponseWriter, r *http.Request, _ func()) {
				if !asks(r, tc.slow) {
					_, _ = io.Copy(io.Discard, r.Body)
					restOfTheStorage(w, r)
					return
				}
				asked.Add(1)
				tc.h(w, r)
			})
			tc.opts.Timeouts = tc.waits
			b := newBackendWith(t, srv, tc.opts)
			started := time.Now()
			if err := within(t, 20*time.Second, func(ctx context.Context) error { return tc.call(ctx, b) }); err != nil {
				t.Errorf("a slow storage was given up on: %v", err)
			}
			if took := time.Since(started); took < steps*step {
				t.Errorf("it took %s, which is not slow enough to show anything", took)
			}
			if got := asked.Load(); got != 1 {
				t.Errorf("the slow request was sent %d times, want once", got)
			}
		})
	}
}

// The bounds are put on an answer as it is read, and end with it: the connection is there for the next
// call, as it was.
func TestAnAnswerReadToItsEndLeavesItsConnection(t *testing.T) {
	var opened atomic.Int32
	srv := httptest.NewUnstartedServer(xmlAnswer(http.StatusOK, emptyListing))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			opened.Add(1)
		}
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	b := newBackend(t, srv)
	for range 5 {
		if err := list(context.Background(), b); err != nil {
			t.Fatal(err)
		}
	}
	if got := opened.Load(); got != 1 {
		t.Errorf("five calls opened %d connections, want 1", got)
	}
}

// listed is one page of a listing.
func listed(next string, keys ...string) string {
	var page strings.Builder
	page.WriteString(`<ListBucketResult>`)
	for _, k := range keys {
		fmt.Fprintf(&page, `<Contents><Key>%s</Key><Size>1</Size></Contents>`, k)
	}
	if next != "" {
		fmt.Fprintf(&page, `<IsTruncated>true</IsTruncated><NextContinuationToken>%s</NextContinuationToken>`, next)
	}
	page.WriteString(`</ListBucketResult>`)
	return page.String()
}

func manyKeys(n int, key func(i int) string) []string {
	keys := make([]string, n)
	for i := range keys {
		keys[i] = key(i)
	}
	return keys
}

// List used to follow a listing for as long as the storage said that there was more, and held all of
// it. It stops with an error, which says how far it got, and never hands back the part it has.
func TestAListingWithoutEndIsRefused(t *testing.T) {
	most := dest.ListingBounds{Objects: 5000, KeyBytes: 1 << 20, Pages: 50}
	short := manyKeys(1000, func(i int) string { return fmt.Sprintf("k%03d", i) })
	long := manyKeys(100, func(i int) string { return fmt.Sprintf("%03d%s", i, strings.Repeat("k", 997)) })
	for _, tc := range []struct {
		name  string
		page  func(n int) string // page n, from 1
		asked int                // the page it stops at
		says  []string
	}{
		{"by its objects", func(n int) string { return listed(fmt.Sprint("token-", n), short...) }, 6, []string{"5000 objects", "20000 bytes"}},
		{"by the bytes of its keys", func(n int) string { return listed(fmt.Sprint("token-", n), long...) }, 11, []string{"1048 objects", "1048000 bytes"}},
		{"by its pages, when they are empty", func(n int) string { return listed(fmt.Sprint("token-", n)) }, 50, []string{"50 pages", "0 objects"}},
		{"by a token that leads back to the same page", func(n int) string { return listed("token", short...) }, 2, []string{"2000 objects", "token"}},
		{"by a page that is not the last and leads nowhere", func(int) string {
			return strings.Replace(listed("", short...), "</ListBucketResult>", "<IsTruncated>true</IsTruncated></ListBucketResult>", 1)
		}, 1, []string{"1000 objects", "not from where"}},
		{"by a key no storage allows", func(int) string { return listed("", "a", strings.Repeat("k", 4000)) }, 1, []string{"1 objects", "4000 bytes"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked atomic.Int32
			store := newReaderStore(t, func(w http.ResponseWriter, r *http.Request) {
				n := int(asked.Add(1))
				if n > 4*most.Pages {
					xmlAnswer(http.StatusOK, emptyListing)(w, r) // so that a List that follows it ends
					return
				}
				xmlAnswer(http.StatusOK, tc.page(n))(w, r)
			})
			b := newReaderBackend(t, store.URL)
			s3backend.ListAtMost(b, most)

			objs, err := b.List(context.Background(), "github.com/")
			if err == nil || objs != nil {
				t.Fatalf("List gave %d objects and %v after %d pages, want an error and none", len(objs), err, asked.Load())
			}
			for _, want := range tc.says {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err = %v, want it to say %q", err, want)
				}
			}
			if got := int(asked.Load()); got != tc.asked {
				t.Errorf("it asked for %d pages, want %d", got, tc.asked)
			}
		})
	}

	// The SDK holds a page before gitdr sees any of it, so a page has its own end.
	t.Run("in one page", func(t *testing.T) {
		const most = 64 << 20
		contents := strings.Repeat(`<Contents><Key>k</Key></Contents>`, 1000)
		sent := 0
		store := newReaderStore(t, func(w http.ResponseWriter, _ *http.Request) {
			_, err := io.WriteString(w, `<ListBucketResult>`)
			for ; err == nil && sent < most; sent += len(contents) {
				_, err = io.WriteString(w, contents)
			}
			_, _ = io.WriteString(w, `</ListBucketResult>`)
		})
		objs, err := newReaderBackend(t, store.URL).List(context.Background(), "github.com/")
		if !errors.Is(err, dest.ErrResponseTooLarge) {
			t.Fatalf("List gave %d objects and %v, want ErrResponseTooLarge", len(objs), err)
		}
	})
}

// A bucket with many pages is listed to its end, with the bounds gitdr has.
func TestAListingOf1500PagesIsRead(t *testing.T) {
	const pages, perPage = 1500, 20
	var asked atomic.Int32
	store := newReaderStore(t, func(w http.ResponseWriter, r *http.Request) {
		n, next := asked.Add(1), ""
		if n < pages {
			next = fmt.Sprint("token-", n)
		}
		xmlAnswer(http.StatusOK, listed(next, manyKeys(perPage, func(i int) string {
			return fmt.Sprintf("github.com/octo/manifests/%05d-%02d.manifest.json", n, i)
		})...))(w, r)
	})
	objs, err := newReaderBackend(t, store.URL).List(context.Background(), "github.com/octo/manifests/")
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != pages*perPage || objs[len(objs)-1].Key != "github.com/octo/manifests/01500-19.manifest.json" {
		t.Errorf("List gave %d objects, the last %q, want all %d", len(objs), objs[len(objs)-1].Key, pages*perPage)
	}
}

// A storage at an endpoint used to be able to send gitdr anywhere, a 307 to plain http on another host
// included. It is not followed, whatever the call and the status, and the error says what to do about it.
func TestAStorageCannotSendGitdrToAnotherAddress(t *testing.T) {
	parts := s3backend.Options{MultipartThreshold: 5 * mib, PartSize: 5 * mib}
	for _, tc := range []struct {
		name string
		opts s3backend.Options
		asks func(r *http.Request) bool // the request the storage sends elsewhere
		call storageCall
	}{
		{"a listing", s3backend.Options{}, func(r *http.Request) bool { return asks(r, isList) }, list},
		{"an object", s3backend.Options{}, func(r *http.Request) bool { return asks(r, isRead) }, read},
		{"the check before a write", s3backend.Options{}, func(r *http.Request) bool { return r.Method == http.MethodHead }, write(1000)},
		{"a write", s3backend.Options{}, func(r *http.Request) bool { return asks(r, isWrite) }, write(1000)},
		{"the start of an upload", parts, func(r *http.Request) bool { return asks(r, "POST uploads") }, write(6 * mib)},
		{"a part", parts, func(r *http.Request) bool { return r.URL.Query().Get("partNumber") == "2" }, write(6 * mib)},
		{"completing an upload", parts, func(r *http.Request) bool { return asks(r, isComplete) }, write(6 * mib)},
		{"the bucket's lock", s3backend.Options{}, func(r *http.Request) bool { return r.URL.Query().Has("object-lock") }, func(ctx context.Context, b *s3backend.Backend) error {
			st, err := b.VerifyWorm(ctx)
			return cmp.Or(st.Refusal, err) // the store answered, so this is a verdict: unknown, and why
		}},
	} {
		for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
			t.Run(fmt.Sprintf("%s, %d", tc.name, status), func(t *testing.T) {
				var reached, sent atomic.Int32
				var head atomic.Bool
				elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
				defer elsewhere.Close()
				srv := storage(t, false, func(w http.ResponseWriter, r *http.Request, _ func()) {
					_, _ = io.Copy(io.Discard, r.Body)
					if !tc.asks(r) {
						restOfTheStorage(w, r)
						return
					}
					sent.Add(1)
					head.Store(r.Method == http.MethodHead)
					w.Header().Set("Location", elsewhere.URL+"/latest/meta-data?token=marker")
					w.WriteHeader(status)
					_, _ = io.WriteString(w, `<Error><Code>PermanentRedirect</Code><Message>It is over there.</Message></Error>`)
				})

				err := tc.call(context.Background(), newBackendWith(t, srv, tc.opts))
				if n := reached.Load(); n != 0 {
					t.Errorf("%d requests reached the other address", n)
				}
				if err == nil {
					t.Fatal("no error")
				}
				host := strings.TrimPrefix(elsewhere.URL, "http://")
				if !strings.Contains(err.Error(), "another address, on host \""+host) || !strings.Contains(err.Error(), "set the endpoint") {
					t.Errorf("err = %v, want it to name %s and the endpoint setting", err, host)
				}
				if strings.Contains(err.Error(), "meta-data") || strings.Contains(err.Error(), "marker") {
					t.Errorf("err = %v, which repeats more of the address than its host", err)
				}
				// The answer to a HEAD has no document, and so no code of the store's.
				var api smithy.APIError
				if !errors.As(err, &api) || (!head.Load() && api.ErrorCode() != "PermanentRedirect") {
					t.Errorf("err = %v, want the store's own code in it", err)
				}
				if n := sent.Load(); n != 1 {
					t.Errorf("the request was sent %d times, want once: the next answer is the same", n)
				}
			})
		}
	}
}

// What is no redirect, or not gitdr's to refuse, is as it was.
func TestARedirectThatIsNoneAndOneOnAWSAreLeftToTheSDK(t *testing.T) {
	t.Run("a bucket in another region", func(t *testing.T) {
		// AWS's answer: a 301 with the code and no address.
		b := newReaderBackend(t, newReaderStore(t, xmlAnswer(http.StatusMovedPermanently,
			`<Error><Code>PermanentRedirect</Code><Message>The bucket is in another region.</Message></Error>`)).URL)
		var api smithy.APIError
		if err := list(context.Background(), b); !errors.As(err, &api) || api.ErrorCode() != "PermanentRedirect" {
			t.Errorf("err = %v, want S3's own PermanentRedirect", err)
		}
	})
	t.Run("without an endpoint", func(t *testing.T) {
		there := newReaderStore(t, xmlAnswer(http.StatusOK, emptyListing))
		here := newReaderStore(t, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, there.URL+r.URL.RequestURI(), http.StatusTemporaryRedirect)
		})
		_ = newReaderBackend(t, here.URL) // for the environment it sets
		t.Setenv("AWS_ENDPOINT_URL_S3", here.URL)
		b, err := s3backend.New(context.Background(), s3backend.Options{Bucket: "b", UsePathStyle: true}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := list(context.Background(), b); err != nil || len(there.seen()) != 1 {
			t.Errorf("err = %v after %d requests there, want the redirect followed as the SDK follows it", err, len(there.seen()))
		}
	})
}

// What a storage says in an error used to reach the log and the manifest whole, once for every
// repository. The text is cut, on a rune and with a mark, and what gitdr decides by, the store's code
// and its message, is not.
func TestWhatAStorageSaysInAnErrorIsCut(t *testing.T) {
	refusal := func(message string) http.HandlerFunc {
		return xmlAnswer(http.StatusForbidden, `<Error><Code>AccessDenied</Code><Message>`+message+`</Message></Error>`)
	}
	for _, tc := range []struct {
		name    string
		h       http.HandlerFunc
		message string // what the store said
		cut     bool
	}{
		{"a megabyte", refusal(strings.Repeat("m", 960<<10)), strings.Repeat("m", 960<<10), true},
		{"runes of three bytes", refusal(strings.Repeat("€", 5000)), strings.Repeat("€", 5000), true},
		{"runes of three bytes, one further on", refusal("a" + strings.Repeat("€", 5000)), "a" + strings.Repeat("€", 5000), true},
		{"runes of three bytes, two further on", refusal("ab" + strings.Repeat("€", 5000)), "ab" + strings.Repeat("€", 5000), true},
		{"a long request id", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Amz-Request-Id", strings.Repeat("r", 200<<10))
			refusal("no")(w, r)
		}, "no", true},
		{"two kilobytes", refusal(strings.Repeat("m", 2<<10)), strings.Repeat("m", 2<<10), true},
		{"a sentence", refusal("User: arn:aws:iam::123456789012:user/gitdr is not authorized to perform: s3:ListBucket"),
			"User: arn:aws:iam::123456789012:user/gitdr is not authorized to perform: s3:ListBucket", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newReaderBackend(t, newReaderStore(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodHead {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				tc.h(w, r)
			}).URL)
			for name, call := range map[string]storageCall{"list": list, "read": read, "write": write(1000)} {
				err := call(context.Background(), b)
				var api smithy.APIError
				if !errors.As(err, &api) || api.ErrorCode() != "AccessDenied" || api.ErrorMessage() != tc.message {
					t.Fatalf("%s: err = %.300v, want the store's own code and message in it", name, err)
				}
				// 1,000 bytes of the store's, and the call and the key in front of them.
				text := err.Error()
				if len(text) > 1200 || !utf8.ValidString(text) {
					t.Errorf("%s: %d bytes, valid UTF-8 %v: %.300q", name, len(text), utf8.ValidString(text), text)
				}
				if marked := strings.Contains(text, "[cut"); marked != tc.cut {
					t.Errorf("%s: marked as cut %v, want %v: %.1300q", name, marked, tc.cut, text)
				}
				if !tc.cut && !strings.Contains(text, tc.message) {
					t.Errorf("%s: %q, want all of what the store said", name, text)
				}
			}
		})
	}
}

// The SDK compares an object with the checksum the storage sent beside it, and quotes that one when
// they differ.
func TestAnErrorFromReadingAnObjectIsCutToo(t *testing.T) {
	b := newReaderBackend(t, newReaderStore(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Amz-Checksum-Crc32", strings.Repeat("c", 200<<10))
		_, _ = io.WriteString(w, "a bundle")
	}).URL)
	err := read(context.Background(), b)
	if err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("err = %.300v, want the checksums to differ", err)
	}
	if text := err.Error(); len(text) > 1200 || !strings.Contains(text, "[cut") {
		t.Errorf("%d bytes of error: %.300q", len(text), text)
	}
}

// Only the start of a long error is read, and the connection is let go.
func TestTheRestOfALongErrorIsNotRead(t *testing.T) {
	const most = 64 << 20
	var sent atomic.Int64
	b := newReaderBackend(t, newReaderStore(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, err := io.WriteString(w, `<Error><Code>AccessDenied</Code><Message>`)
		for piece := strings.Repeat("m", 64<<10); err == nil && sent.Load() < most; sent.Add(int64(len(piece))) {
			_, err = io.WriteString(w, piece)
		}
		_, _ = io.WriteString(w, `</Message></Error>`)
	}).URL)
	if err := list(context.Background(), b); !errors.Is(err, dest.ErrResponseTooLarge) {
		t.Errorf("err = %.300v, want ErrResponseTooLarge", err)
	}
	if got := sent.Load(); got >= most {
		t.Errorf("all %d bytes of the error were taken", got)
	}
}

// An object is not a document: it is read to its end, whatever its size.
func TestALongObjectIsReadToItsEnd(t *testing.T) {
	const size = 20 << 20
	b := newReaderBackend(t, newReaderStore(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(make([]byte, size))
	}).URL)
	for name, open := range map[string]func() (io.ReadCloser, error){
		"the object":       func() (io.ReadCloser, error) { return b.Get(context.Background(), aKey) },
		"a version of one": func() (io.ReadCloser, error) { return b.GetVersion(context.Background(), aKey, "v1") },
	} {
		rc, err := open()
		if err != nil {
			t.Fatal(err)
		}
		n, err := io.Copy(io.Discard, rc)
		_ = rc.Close()
		if err != nil || n != size {
			t.Errorf("%s: read %d bytes and %v, want all %d", name, n, err, size)
		}
	}
}
