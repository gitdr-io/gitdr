package s3

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"gitdr.io/gitdr/internal/dest"
)

// What answers at an endpoint is whatever the operator named, or a customer of whoever runs gitdr for
// others. These bounds keep a storage that misbehaves from holding a run, leading it to another
// address, or flooding its memory and its log. New puts them on the S3 client, so that no caller has to
// remember them.
//
// None of them cuts an answer that is slow and moving. The SDK has a read timeout of its own and leaves
// S3 out of it, because that clock also runs while a request's body is on its way out (aws-sdk-go-v2
// v1.49.1, internal/timeouts). The ones here do not: net/http starts ResponseHeaderTimeout once the
// whole request is written, and movingBody's clock runs only while a read waits.
const (
	// answerTimeout is how long a storage may say nothing, before it begins an answer and in the middle
	// of one. botocore and minio-go both give up after a minute, so a store that needs longer fails
	// with them too. This is twice that, because it begins when the last byte is with the kernel, and
	// over a slow line some are still to be sent. The SDK sends a call three times, so one that nobody
	// answers ends in six minutes.
	answerTimeout = 2 * time.Minute

	// commitTimeout is the same wait where the storage has a large object to put away before it can
	// answer: completing an upload, and a PUT larger than a part. AWS begins its answer to a Complete at
	// once and sends white space until it is done. MinIO and Ceph send nothing until they are, and Ceph
	// allows itself ten minutes (rgw_mp_lock_max_time). A proxy can take a whole PUT before it passes any
	// of it on, as nginx does by default. Giving up on either too early costs gigabytes sent again, and
	// on a locked bucket a second copy that nobody can take away, so this is above all of them. A
	// Complete is sent once, and a PUT's retries end with its deadline.
	commitTimeout = 15 * time.Minute

	// objectTimeout is how long an object may stand still while gitdr reads it. gitdr does not ask for
	// the rest of one that was cut off, and the restore or the verify that was reading it fails, so an
	// object has longer than a document. rclone gives a transfer that has stopped the same five minutes.
	objectTimeout = 5 * time.Minute

	// putTimeout is the deadline for one PUT and its retries, on top of the time its bytes take at
	// slowestLine. It is for a storage that stops taking the bytes, which no other wait here sees. The
	// five minutes are a part's (partTimeout).
	putTimeout = 5 * time.Minute

	// slowestLine is the slowest a PUT may go, in bytes a second: half a megabit, which is what each of
	// four repositories gets of an uplink of two. A part has to go sixteen times as fast, and a PUT never
	// had to go at any speed, so this only has to end. The largest PUT, 4 GiB, has 18 hours of it, and
	// one that takes longer is not done in a day.
	slowestLine = 64 << 10

	// documentLimit is the most gitdr reads of an answer that is not an object's bytes. The longest is a
	// page of 1,000 objects: 1.4 MB when every key is S3's longest, 1,024 bytes, and 6.5 MB when each of
	// those bytes has to be escaped. The SDK holds a page before gitdr sees any of it, so a listing's
	// bounds need this one too.
	documentLimit = 8 << 20

	// errorLimit is the most gitdr reads of an error, which is a few hundred bytes. It is what doctor
	// reads of any answer.
	errorLimit = 1 << 20

	// errorText is the most of an error's text that gitdr passes on, in bytes. The longest that says
	// something is AWS's about a denied call, which names the caller, the action, the object and the
	// policy in about 500.
	errorText = 1000
)

// Timeouts are the waits above. 0 is gitdr's own; a test sets one it can sit through.
type Timeouts struct {
	Answer time.Duration
	Commit time.Duration
	Object time.Duration
	Put    time.Duration
}

func (t Timeouts) orOwn() Timeouts {
	return Timeouts{
		Answer: cmp.Or(t.Answer, answerTimeout),
		Commit: cmp.Or(t.Commit, commitTimeout),
		Object: cmp.Or(t.Object, objectTimeout),
		Put:    cmp.Or(t.Put, putTimeout),
	}
}

// bounded is the SDK's own HTTP client with the bounds on it. With an endpoint set it follows no redirect,
// and the answer that carries one is the answer. AWS's own redirects, without an endpoint, stay as the
// SDK follows them.
func bounded(sdk awss3.HTTPClient, endpoint bool, partSize int64, waits Timeouts) awss3.HTTPClient {
	own, ok := sdk.(*awshttp.BuildableClient)
	if !ok { // it always is one, since New gives the SDK no other
		own = awshttp.NewBuildableClient()
	}
	waiting := func(begin time.Duration) awss3.HTTPClient {
		client := own.WithTransportOptions(func(t *http.Transport) { t.ResponseHeaderTimeout = begin })
		if !endpoint {
			return client
		}
		return &http.Client{
			Transport:     client.GetTransport(),
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	return boundedClient{quick: waiting(waits.Answer), patient: waiting(waits.Commit), partSize: partSize, waits: waits}
}

// boundedClient bounds every answer: how long it takes to begin, how long it stands still, and, unless
// it is an object's bytes, how long it is.
type boundedClient struct {
	quick, patient awss3.HTTPClient // waiting waits.Answer and waits.Commit for an answer to begin
	partSize       int64            // a request that sends more than this sends a large object
	waits          Timeouts
}

func (c boundedClient) Do(req *http.Request) (*http.Response, error) {
	ctx, stop := context.WithCancel(req.Context())
	call, client, wait := middleware.GetOperationName(ctx), c.quick, c.waits.Answer
	if call == "CompleteMultipartUpload" || req.ContentLength > c.partSize {
		client, wait = c.patient, c.waits.Commit
	}
	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		stop()
		return nil, err
	}
	body := &movingBody{ReadCloser: resp.Body, wait: wait, stop: stop}
	switch {
	case resp.StatusCode > 299:
		resp.Body = dest.LimitBody(body, errorLimit)
	case call == "GetObject":
		body.wait = c.waits.Object
		resp.Body = body
	default:
		resp.Body = dest.LimitBody(body, documentLimit)
	}
	return resp, nil
}

// movingBody is an answer that has to keep moving. A read that waits longer than wait for the next of
// it fails and ends the request. Between two reads no clock runs: gitdr may take as long as it needs
// with what it has.
type movingBody struct {
	io.ReadCloser
	wait    time.Duration
	stop    context.CancelFunc // ends the request, and with it a read that waits
	stalled bool
}

func (b *movingBody) Read(p []byte) (int, error) {
	clock := time.AfterFunc(b.wait, b.stop)
	n, err := b.ReadCloser.Read(p)
	if !clock.Stop() {
		b.stalled = true
	}
	if b.stalled && err != nil && err != io.EOF {
		// A timeout by its type, so the SDK sends a short call again and doctor calls it one.
		err = fmt.Errorf("the storage stopped in the middle of its answer and sent nothing for %s: %w", b.wait, os.ErrDeadlineExceeded)
	}
	return n, err
}

func (b *movingBody) Close() error {
	defer b.stop()
	return b.ReadCloser.Close()
}

// namesRedirect says what happened in the error of a call whose answer was another address, and what to
// set. It is an option for a client with an endpoint set, which follows none (bounded). The error stays
// the SDK's, with the store's own code when it gave one, as Ceph does for a bucket in another zone group.
//
// The address is named by its host alone: the rest of it is the storage's to choose, and can carry
// anything.
func namesRedirect(stack *middleware.Stack) error {
	return stack.Deserialize.Add(middleware.DeserializeMiddlewareFunc("gitdr:NamesRedirect",
		func(ctx context.Context, in middleware.DeserializeInput, next middleware.DeserializeHandler) (
			middleware.DeserializeOutput, middleware.Metadata, error,
		) {
			out, md, err := next.HandleDeserialize(ctx, in)
			resp, ok := out.RawResponse.(*smithyhttp.Response)
			if err == nil || !ok || resp.StatusCode/100 != 3 {
				return out, md, err
			}
			// AWS says that a bucket is in another region with a 301 that names no address, and that one
			// is left as it is.
			if to, unnamed := resp.Location(); unnamed == nil {
				err = fmt.Errorf("the storage sent gitdr to another address, on host %q, and gitdr does not follow; set the endpoint to the address the storage answers at: %w", to.Host, err)
			}
			return out, md, err
		}), middleware.Before)
}

// shortErrors keeps what a storage says in an error to errorText bytes, in the error of a call and in
// the one a read of an object ends with, where the SDK quotes the checksum the storage sent. It is an
// option for the S3 client, and the outermost thing to touch an answer, so everything the storage put
// in the text is in it by then: its message, its request IDs, a header that could not be read.
func shortErrors(stack *middleware.Stack) error {
	return stack.Deserialize.Add(middleware.DeserializeMiddlewareFunc("gitdr:ShortErrors",
		func(ctx context.Context, in middleware.DeserializeInput, next middleware.DeserializeHandler) (
			middleware.DeserializeOutput, middleware.Metadata, error,
		) {
			out, md, err := next.HandleDeserialize(ctx, in)
			if object, ok := out.Result.(*awss3.GetObjectOutput); ok && object.Body != nil {
				object.Body = shortReads{object.Body}
			}
			return out, md, short(err)
		}), middleware.Before)
}

type shortReads struct{ io.ReadCloser }

func (r shortReads) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	return n, short(err)
}

// short is err, or, where its text is longer than errorText, err with the text cut there, on a rune, and
// marked. Only the text is: the error inside is whole, so its type, its code and the store's message
// are found in it as before.
func short(err error) error {
	if err == nil {
		return nil
	}
	text := err.Error()
	if len(text) <= errorText {
		return err
	}
	mark := fmt.Sprintf(" [cut: it was %d bytes]", len(text))
	return &shortError{text: strings.ToValidUTF8(text[:errorText-len(mark)], "") + mark, err: err}
}

type shortError struct {
	text string
	err  error
}

func (e *shortError) Error() string { return e.text }
func (e *shortError) Unwrap() error { return e.err }
