package dest_test

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"

	"gitdr.io/gitdr/internal/dest"
)

const mib = 1 << 20

// answer is a body of size bytes, counting what anything takes from it.
type answer struct {
	size, taken int64
	closed      bool
}

func (a *answer) Read(p []byte) (int, error) {
	if a.taken >= a.size {
		return 0, io.EOF
	}
	n := min(int64(len(p)), a.size-a.taken)
	for i := range n {
		p[i] = 'x'
	}
	a.taken += n
	return int(n), nil
}

func (a *answer) Close() error { a.closed = true; return nil }

// A 64 MiB answer stops at the cap: exactly the cap is delivered, then ErrResponseTooLarge, and
// one byte past the cap is all that is ever taken from the answer. It is the byte that tells a
// long answer from one of exactly the cap.
func TestLimitBodyStopsALongAnswerAtTheCap(t *testing.T) {
	src := &answer{size: 64 * mib}
	body := dest.LimitBody(src, mib)

	got, err := io.Copy(io.Discard, body)
	if !errors.Is(err, dest.ErrResponseTooLarge) {
		t.Fatalf("err = %v, want ErrResponseTooLarge", err)
	}
	if got != mib {
		t.Errorf("delivered %d bytes, want exactly %d", got, mib)
	}
	if src.taken > mib+1 {
		t.Errorf("took %d bytes from the answer, want at most %d", src.taken, mib+1)
	}

	// And it stays refused, so a caller that drains the rest drains nothing.
	if n, err := body.Read(make([]byte, 32<<10)); n != 0 || !errors.Is(err, dest.ErrResponseTooLarge) {
		t.Errorf("a read after the cap gave %d bytes and %v", n, err)
	}
	if err := body.Close(); err != nil || !src.closed {
		t.Errorf("close: %v, closed the answer: %v", err, src.closed)
	}
}

func TestLimitBodyLeavesAShortAnswerAlone(t *testing.T) {
	for _, size := range []int{0, 1, mib - 1, mib} {
		want := bytes.Repeat([]byte("y"), size)
		got, err := io.ReadAll(dest.LimitBody(io.NopCloser(bytes.NewReader(want)), mib))
		if err != nil {
			t.Errorf("%d bytes: %v", size, err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%d bytes: got %d back", size, len(got))
		}
	}
	// One past the cap is too large, and the cap is delivered.
	got, err := io.ReadAll(dest.LimitBody(io.NopCloser(strings.NewReader(strings.Repeat("z", mib+1))), mib))
	if !errors.Is(err, dest.ErrResponseTooLarge) || len(got) != mib {
		t.Errorf("cap+1 bytes: %d delivered, err %v", len(got), err)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// A capped transport caps every body. An answer's own cap is met by whoever reads it, and an error's
// by the request, since Google's library drops the reason an error's body stopped short.
func TestLimitTransportCapsEveryBody(t *testing.T) {
	broken := errors.New("the connection broke")
	for _, tc := range []struct {
		name            string
		status          int
		body            io.ReadCloser
		request, reader error
		read            int
	}{
		{"a short answer", 200, &answer{size: mib}, nil, nil, mib},
		{"a long answer", 200, &answer{size: 64 * mib}, nil, dest.ErrResponseTooLarge, mib},
		{"a short error", 403, &answer{size: mib}, nil, nil, mib},
		{"a long error", 403, &answer{size: 64 * mib}, dest.ErrResponseTooLarge, nil, 0},
		{"an error cut short", 503, io.NopCloser(iotest.ErrReader(broken)), broken, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := roundTrip(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: tc.status, Body: tc.body}, nil
			})
			resp, err := dest.LimitTransport(next, mib).RoundTrip(&http.Request{})
			if !errors.Is(err, tc.request) {
				t.Fatalf("RoundTrip = %v, want %v", err, tc.request)
			}
			if tc.request != nil {
				if a, ok := tc.body.(*answer); ok && (!a.closed || a.taken > mib+1) {
					t.Errorf("closed %v, %d bytes taken; want it closed after at most %d", a.closed, a.taken, mib+1)
				}
				return
			}
			got, err := io.Copy(io.Discard, resp.Body)
			if !errors.Is(err, tc.reader) || got != int64(tc.read) {
				t.Errorf("read %d bytes, %v; want %d, %v", got, err, tc.read, tc.reader)
			}
			if err := resp.Body.Close(); err != nil || !tc.body.(*answer).closed {
				t.Errorf("close: %v, closed the answer: %v", err, tc.body.(*answer).closed)
			}
		})
	}

	failing := roundTrip(func(*http.Request) (*http.Response, error) { return nil, broken })
	resp, err := dest.LimitTransport(failing, mib).RoundTrip(&http.Request{})
	if err == nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, broken) {
		t.Errorf("a failed request came back as %v", err)
	}
}

// A store's error code reaches a log, a signed manifest and doctor's document, so only something
// shaped like a code gets through.
func TestShapedCodeLetsThroughOnlyACode(t *testing.T) {
	for _, tc := range []struct {
		in, want string
	}{
		{"AccessDenied", "AccessDenied"},
		{"ObjectLockConfigurationNotFoundError", "ObjectLockConfigurationNotFoundError"},
		{"notFound", "notFound"},
		{"XAmzContentSHA256Mismatch", "XAmzContentSHA256Mismatch"},
		{"Some.Code2", "Some.Code2"},
		{"A", "A"},
		{"A" + strings.Repeat("b", 63), "A" + strings.Repeat("b", 63)},

		{"", dest.UnnamedCode},
		{"A" + strings.Repeat("b", 64), dest.UnnamedCode},
		{"2xx", dest.UnnamedCode},
		{".Code", dest.UnnamedCode},
		{"Access Denied", dest.UnnamedCode},
		{"gitdr-marker", dest.UnnamedCode},
		{"<script>", dest.UnnamedCode},
		{"Code\n", dest.UnnamedCode},
		{"Code\x1b[2J", dest.UnnamedCode},
		{"Cödé", dest.UnnamedCode},
		{"https://example.com", dest.UnnamedCode},
	} {
		if got := dest.ShapedCode(tc.in); got != tc.want {
			t.Errorf("ShapedCode(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
