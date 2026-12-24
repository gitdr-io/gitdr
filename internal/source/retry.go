package source

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// A source only reads, so a request that failed for a reason likely to pass can be sent again and
// changes nothing by it. The rule is here once for every source: how often, after how long, which broken
// connections count, and what a person reads when it did not help.

// tries is how many times a request is sent before its failure is the answer.
const tries = 4

// WaitToRetry is for a request that has now failed so many times, each time for a reason likely to
// pass. It returns nil when it is time to send it again: after one second, then two, then four, with
// Jitter on each. Otherwise it returns the error to give up with, marked ErrTransient: err when the
// tries are used up, or what ended the wait.
func WaitToRetry(ctx context.Context, failed int, err error, sleep func(context.Context, time.Duration) error, log *slog.Logger) error {
	if failed >= tries {
		return Transient(fmt.Errorf("after %d tries: %w", failed, err))
	}
	wait := time.Second<<(failed-1) + Jitter()
	log.Warn("a request to the source failed; sending it again", "in", wait.Round(time.Millisecond), "err", err)
	if serr := sleep(ctx, wait); serr != nil {
		return Transient(fmt.Errorf("stopped retrying: %w: %w", serr, err))
	}
	return nil
}

// Jitter spreads the requests that waited together, so they do not all return in the same instant.
// Under a second, from crypto/rand though nothing here is secret: semgrep refuses math/rand.
func Jitter() time.Duration {
	var b [8]byte
	_, _ = rand.Read(b[:]) // never fails since Go 1.24
	return time.Duration(binary.BigEndian.Uint64(b[:]) % uint64(time.Second))
}

// Sleep waits for d, or until ctx is done.
func Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// BrokeOff returns err in words for a person when it says that the connection to service, "GitHub" say,
// broke before a whole answer came, for a reason that can pass by itself. For any other error it returns
// nil, and for every error once ctx is over: then the run ended the request, not the connection.
func BrokeOff(ctx context.Context, service string, err error) error {
	if err == nil || ctx.Err() != nil {
		return nil
	}
	why, broke := whyItBroke(err)
	if !broke {
		return nil
	}
	return &brokenError{service: service, why: why, err: err}
}

type brokenError struct {
	service, why string
	err          error
}

func (e *brokenError) Error() string {
	words := "the connection to " + e.service + " broke off before the whole answer came"
	if e.why != "" {
		words += ": " + e.why
	}
	return words
}

func (e *brokenError) Unwrap() error { return e.err }

// whyItBroke is a list of the errors that count as a broken connection, and so what is not on it is not
// asked again: a certificate gitdr does not trust, a redirect it refused, a host name that does not exist,
// an answer that came whole and is not what the API answers. An answer over plain http that ended inside its
// headers is not on it either: Go says the same of it as of a server that does not speak HTTP.
//
// why is Go's own text without the URL, which the caller's words stand for. It is empty for an end of
// the answer, where all Go says is "EOF".
func whyItBroke(err error) (why string, broke bool) {
	why = err.Error()
	request, unanswered := errors.AsType[*url.Error](err)
	if unanswered {
		why = request.Err.Error()
	}
	// A lookup is judged before anything else, because one that failed for good can call itself a
	// timeout as well.
	if e, ok := errors.AsType[*net.DNSError](err); ok {
		return why, !e.IsNotFound && (e.IsTemporary || e.IsTimeout)
	}
	// The answer ended early. When nothing said how long it was going to be, only its JSON tells. A bare
	// io.EOF is not one of these: a decoder says that of an answer that came whole and is empty.
	if errors.Is(err, io.ErrUnexpectedEOF) || unanswered && errors.Is(err, io.EOF) {
		return "", true
	}
	// The server hung up before the request was on the connection. Go says this of it, or that the server
	// closed an idle connection, by which half of the client is faster.
	if errors.Is(err, net.ErrClosed) {
		return "", true
	}
	if e, ok := errors.AsType[*json.SyntaxError](err); ok {
		return "", e.Error() == "unexpected end of JSON input"
	}
	for _, gone := range []error{
		syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.ECONNABORTED, syscall.EPIPE,
		syscall.EHOSTUNREACH, syscall.ENETUNREACH,
	} {
		if errors.Is(err, gone) {
			return why, true
		}
	}
	// A timeout, of the connection, of the TLS handshake or of the answer. The client's own is a
	// "context deadline exceeded", which would read as if the run had come to its deadline.
	innermost := err
	for e := err; e != nil; e = errors.Unwrap(e) {
		if t, ok := e.(interface{ Timeout() bool }); ok && t.Timeout() {
			if errors.Is(e, context.DeadlineExceeded) {
				why = "it took too long"
			}
			return why, true
		}
		innermost = e
	}
	// What is left has no type to go by, only Go's words: for a server that hung up before the request was
	// on the connection, or two bytes before the end of an answer in chunks; for an HTTP/2 connection that
	// died, which can come to light under another request; and for the end of an HTTP/2 stream, and of a
	// connection the server said it would end.
	switch text := innermost.Error(); {
	case text == "http: server closed idle connection", text == "http: unexpected EOF reading trailer",
		strings.HasPrefix(text, "http2: client conn"):
		return "", true
	case strings.HasPrefix(text, "stream error: stream ID "):
		return text, true
	case strings.HasPrefix(text, "http2: ") && strings.Contains(text, "GOAWAY"):
		return "the server ended it", true // the rest of the text can be the server's
	}
	return "", false
}
