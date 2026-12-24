package github

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"gitdr.io/gitdr/internal/memnet"
	"gitdr.io/gitdr/internal/source"
)

// An answer that breaks off is asked for again, as one that is a 5xx is. The breaks are a server's that
// hangs up, resets, goes quiet or stops half way, met by Go's client and go-github on a network in memory,
// where the minute a quiet server is given takes no time and nothing else can use it up.
//
// Up to v0.1.28 any one of them failed the repository whose metadata it met, and one on the listing
// failed the run.

// breakage does something with a request other than answer it whole. body is the whole answer.
type breakage func(w http.ResponseWriter, r *http.Request, body string)

// hijacked is the connection a request came on, taken from the server.
func hijacked(w http.ResponseWriter) *memnet.Conn {
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		panic(err)
	}
	return conn.(*memnet.Conn)
}

const answerHead = "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nConnection: close\r\n"

// breakages are the ways, by name. bare says that Go has nothing to add to it but "EOF", and lasts is how
// long such a request goes on.
var breakages = []struct {
	name  string
	bare  bool
	lasts time.Duration
	do    breakage
}{
	{"cut, its length declared", true, 0, func(w http.ResponseWriter, _ *http.Request, body string) {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = io.WriteString(w, body[:len(body)/2])
		_ = http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	}},
	{"cut, in chunks", true, 0, func(w http.ResponseWriter, _ *http.Request, body string) {
		_, _ = io.WriteString(w, body[:len(body)/2])
		_ = http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	}},
	{"cut, with no length to miss", true, 0, func(w http.ResponseWriter, _ *http.Request, body string) {
		conn := hijacked(w)
		_, _ = io.WriteString(conn, answerHead+"\r\n"+body[:len(body)/2])
		_ = conn.Close()
	}},
	{"hung up", true, 0, func(w http.ResponseWriter, _ *http.Request, _ string) { _ = hijacked(w).Close() }},
	{"reset", false, 0, func(w http.ResponseWriter, _ *http.Request, _ string) { _ = hijacked(w).Reset() }},
	{"quiet from the start", false, time.Minute, func(_ http.ResponseWriter, r *http.Request, _ string) { <-r.Context().Done() }},
	{"quiet half way", false, time.Minute, func(w http.ResponseWriter, r *http.Request, body string) {
		_, _ = io.WriteString(w, body[:len(body)/2])
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}},
}

// brokenCalls are the two things a run asks GitHub for: the list, broken on its second page, and a
// repository's metadata, broken on its issues.
var brokenCalls = []struct {
	name, path string
	whole      func(r *http.Request, n int) reply
	run        func(ctx context.Context, s *Source) (string, error) // what it got, in a line
	want       string
	before     int // requests to path that are answered before the ones that break
}{
	{
		name: "the list", path: "/installation/repositories", before: 1,
		whole: func(r *http.Request, _ int) reply {
			if r.URL.Query().Get("page") == "2" {
				return repoPage(0, "b")
			}
			return repoPage(2, "a")
		},
		run: func(ctx context.Context, s *Source) (string, error) {
			repos, err := s.ListRepos(ctx, source.Filter{})
			return slugs(repos), err
		},
		want: "octo/a,octo/b",
	},
	{
		name: "metadata", path: "/repos/octo/hello/issues",
		whole: func(r *http.Request, _ int) reply {
			if strings.HasSuffix(r.URL.Path, "/issues") {
				return reply{status: http.StatusOK, body: `[{"number":7,"title":"broken window"}]`}
			}
			return metadataReply(r)
		},
		run: func(ctx context.Context, s *Source) (string, error) {
			b, err := s.FetchMetadata(ctx, source.Repo{Host: "github.com", Owner: "octo", Name: "hello"})
			var doc struct{ Issues []struct{ Title string } }
			if err == nil {
				err = json.Unmarshal(b, &doc)
			}
			titles := make([]string, len(doc.Issues))
			for i, issue := range doc.Issues {
				titles[i] = issue.Title
			}
			return strings.Join(titles, ","), err
		},
		want: "broken window",
	},
}

// inMemory is newFakeAPI and clockedSource on a network in memory, with a connection to every request. On
// one it kept, Go's client sends a request again by itself when the server hangs up before it answers, and
// that would be counted here.
func inMemory(t *testing.T, key []byte, clock *fakeClock, answer func(r *http.Request, n int) reply) (*fakeAPI, *Source) {
	t.Helper()
	network := memnet.New()
	api := startFakeAPI(t, &httptest.Server{Listener: network, Config: &http.Server{}}, clock, answer)
	s, err := newSource(Options{BaseURL: api.URL, AppID: 1, InstallationID: 123, PrivateKeyPEM: key}, nil,
		&http.Transport{DialContext: network.DialContext, DisableKeepAlives: true})
	if err != nil {
		t.Fatal(err)
	}
	s.now, s.sleep = clock.now, clock.sleep
	return api, s
}

func TestABrokenConnectionIsTriedAgain(t *testing.T) {
	key := testKeyPEM(t)
	for _, call := range brokenCalls {
		for _, tc := range breakages {
			for _, breaksOff := range []int{2, 100} {
				name := call.name + ", " + tc.name + map[int]string{2: ", twice", 100: ", every time"}[breaksOff]
				memnet.Run(t, name, func(t *testing.T) {
					clock, start := newFakeClock(), time.Now()
					api, s := inMemory(t, key, clock, func(r *http.Request, n int) reply {
						a := call.whole(r, n)
						if strings.HasSuffix(r.URL.Path, call.path) && n >= call.before && n < call.before+breaksOff {
							a.breaks = tc.do
						}
						return a
					})

					got, err := call.run(context.Background(), s)
					asked, slept := api.count(call.path)-call.before, clock.sleeps()
					if took, want := time.Since(start), tc.lasts*time.Duration(min(breaksOff, 4)); took != want {
						t.Errorf("the requests that broke off went on for %s, want %s", took, want)
					}
					if breaksOff == 2 {
						if err != nil || got != call.want {
							t.Errorf("got %q, %v; want %q", got, err, call.want)
						}
						if asked != 3 || len(slept) != 2 {
							t.Fatalf("asked %d times and waited %v, want 3 times and two waits", asked, slept)
						}
					} else {
						assertBrokeOff(t, err, tc.bare)
						if asked != 4 || len(slept) != 3 {
							t.Fatalf("asked %d times and waited %v, want 4 times and three waits", asked, slept)
						}
					}
					for i, floor := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}[:len(slept)] {
						if slept[i] < floor || slept[i] >= floor+time.Second {
							t.Errorf("wait %d = %s, want at least %s and under a second more", i+1, slept[i], floor)
						}
					}
				})
			}
		}
	}
}

// assertBrokeOff fails unless err tells a person that the connection to GitHub broke off, and tells the
// pipeline that the next run will probably get through.
func assertBrokeOff(t *testing.T, err error, bare bool) {
	t.Helper()
	const words = "the connection to GitHub broke off before the whole answer came"
	if err == nil || !strings.Contains(err.Error(), words) || strings.Contains(err.Error(), "EOF") {
		t.Errorf("the error is %v; want it to say %q and nothing of an EOF", err, words)
	} else if bare != strings.HasSuffix(err.Error(), words) {
		t.Errorf("the error is %v; want a reason after the words: %v", err, !bare)
	}
	if !errors.Is(err, source.ErrTransient) {
		t.Errorf("not marked transient: %v", err)
	}
}

// What a network does to a connection before a server has it: refuses it, or does not find the host.
// Only a host that is not found for now is looked for again.
func TestAHostThatCannotBeReachedIsTriedAgain(t *testing.T) {
	key := testKeyPEM(t)
	for _, tc := range []struct {
		name  string
		err   error
		again bool
		says  string // empty for nothing but that it broke off
	}{
		{"refused", &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}, true, "connection refused"},
		{"a name that does not resolve for now", &net.OpError{Op: "dial", Net: "tcp",
			Err: &net.DNSError{Err: "server misbehaving", Name: "api.github.com", IsTemporary: true}}, true, "server misbehaving"},
		{"a name that does not exist", &net.OpError{Op: "dial", Net: "tcp",
			Err: &net.DNSError{Err: "no such host", Name: "api.github.com", IsNotFound: true}}, false, "no such host"},
		// An error with no type, only Go's words, which go-github and the App's transport must leave alone.
		{"a connection that died before its first request", errors.New("http2: client conn could not be established"), true, ""},
	} {
		for _, fails := range []int32{2, 100} {
			t.Run(tc.name+map[int32]string{2: ", twice", 100: ", every time"}[fails], func(t *testing.T) {
				clock := newFakeClock()
				api := newFakeAPI(t, clock, inOrder(repoPage(0, "hello")))
				var dials atomic.Int32
				s, err := newSource(Options{BaseURL: api.URL, AppID: 1, InstallationID: 123, PrivateKeyPEM: key}, nil, &http.Transport{
					DisableKeepAlives: true, // so that every request dials
					DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
						if dials.Add(1) <= fails {
							return nil, tc.err
						}
						return (&net.Dialer{}).DialContext(ctx, network, addr)
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				s.now, s.sleep = clock.now, clock.sleep

				repos, err := s.ListRepos(context.Background(), source.Filter{})
				if tc.again && fails == 2 {
					if err != nil || slugs(repos) != "octo/hello" || len(clock.sleeps()) != 2 {
						t.Errorf("ListRepos = %s, %v after %v; want octo/hello after two waits", slugs(repos), err, clock.sleeps())
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), tc.says) {
					t.Errorf("ListRepos = %v, want it to say %q", err, tc.says)
				}
				if tc.again {
					assertBrokeOff(t, err, tc.says == "")
				}
				if want := map[bool]int{true: 3, false: 0}[tc.again]; len(clock.sleeps()) != want || errors.Is(err, source.ErrTransient) != tc.again {
					t.Errorf("waited %v, transient %v; want %d waits and %v", clock.sleeps(), errors.Is(err, source.ErrTransient), want, tc.again)
				}
			})
		}
	}
}

// What asking again would not change comes back at once, and is not taken for a failure that will pass:
// an answer that came whole and is not GitHub's, and a server whose certificate gitdr does not trust.
// A redirect it refuses is TestARedirectNeverTakesTheTokenOffTheAPI's.
func TestAWholeAnswerAndARefusedCertificateAreNotTriedAgain(t *testing.T) {
	key := testKeyPEM(t)
	for _, tc := range []struct{ name, body, says string }{
		{"a page", "<html><body>sign in</body></html>", "invalid character"},
		{"JSON that is no list", `"soon"`, "cannot unmarshal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := newFakeClock()
			api := newFakeAPI(t, clock, inOrder(reply{status: http.StatusOK, body: tc.body}))
			_, err := clockedSource(t, api, key, clock).ListRepos(context.Background(), source.Filter{})
			if err == nil || !strings.Contains(err.Error(), tc.says) || errors.Is(err, source.ErrTransient) {
				t.Errorf("ListRepos = %v; want it to say %q and not be transient", err, tc.says)
			}
			if len(api.requests()) != 1 || len(clock.sleeps()) != 0 {
				t.Errorf("asked %v and waited %v, want one request and no wait", api.requests(), clock.sleeps())
			}
		})
	}
	t.Run("a certificate from nobody gitdr trusts", func(t *testing.T) {
		clock := newFakeClock()
		srv := httptest.NewUnstartedServer(http.NotFoundHandler())
		srv.Config.ErrorLog = log.New(io.Discard, "", 0) // it complains of the client that hung up
		srv.StartTLS()
		t.Cleanup(srv.Close)
		s, err := newSource(Options{BaseURL: srv.URL, AppID: 1, InstallationID: 123, PrivateKeyPEM: key}, nil, &http.Transport{})
		if err != nil {
			t.Fatal(err)
		}
		s.now, s.sleep = clock.now, clock.sleep
		_, err = s.ListRepos(context.Background(), source.Filter{})
		if err == nil || !strings.Contains(err.Error(), "certificate") || errors.Is(err, source.ErrTransient) || len(clock.sleeps()) != 0 {
			t.Errorf("ListRepos = %v after %v; want the certificate refused at once", err, clock.sleeps())
		}
	})
}

// A run that was stopped, or ran out of its own time, does not go on trying, and does not blame the
// connection.
func TestAStoppedRunDoesNotTryAgain(t *testing.T) {
	key := testKeyPEM(t)
	cut := breakages[0].do
	for _, tc := range []struct {
		name string
		// The context ends while the request is out, or while the source waits to send it again.
		duringTheWait bool
		deadline      bool
	}{
		{name: "stopped while the answer was coming"},
		{name: "stopped while it waited", duringTheWait: true},
		{name: "out of time while the answer was coming", deadline: true},
	} {
		memnet.Run(t, tc.name, func(t *testing.T) {
			clock := newFakeClock()
			ctx, cancel := context.WithCancel(context.Background())
			if tc.deadline {
				ctx, cancel = context.WithTimeout(context.Background(), 30*time.Second)
			}
			defer cancel()
			api, s := inMemory(t, key, clock, func(*http.Request, int) reply {
				a := repoPage(0, "hello")
				a.breaks = func(w http.ResponseWriter, r *http.Request, body string) {
					switch {
					case tc.deadline:
						<-r.Context().Done()
					case !tc.duringTheWait:
						cancel()
						<-r.Context().Done()
					default:
						cut(w, r, body)
					}
				}
				return a
			})
			s.sleep = func(ctx context.Context, _ time.Duration) error {
				cancel()
				return source.Sleep(ctx, time.Hour)
			}
			_, err := s.ListRepos(ctx, source.Filter{})
			want := context.Canceled
			if tc.deadline {
				want = context.DeadlineExceeded
			}
			if !errors.Is(err, want) {
				t.Errorf("ListRepos = %v, want %v", err, want)
			}
			if err != nil && !tc.duringTheWait && strings.Contains(err.Error(), "broke off") {
				t.Errorf("the error blames the connection for a run that ended: %v", err)
			}
			if n := len(api.requests()); n != 1 {
				t.Errorf("%d requests, want the one that was out when the run ended", n)
			}
		})
	}
}

// The token git is given is minted outside any API request, when the one gitdr holds is about to
// expire, and the endpoint that mints it can break off like any other.
func TestGitsTokenOutlivesABrokenConnection(t *testing.T) {
	key := testKeyPEM(t)
	for _, tc := range breakages {
		memnet.Run(t, tc.name, func(t *testing.T) {
			clock, start := newFakeClock(), time.Now()
			api, s := inMemory(t, key, clock, inOrder())
			api.failMints(1, http.StatusOK)
			api.mintBreaks = tc.do
			header, err := s.GitAuthHeader(context.Background())
			if err != nil || !strings.HasPrefix(header, "Authorization: Basic ") {
				t.Errorf("GitAuthHeader = %q, %v; want a header", header, err)
			}
			if api.minted() != 2 || len(clock.sleeps()) != 1 || time.Since(start) != tc.lasts {
				t.Errorf("asked for a token %d times in %s and waited %v, want twice in %s and one wait",
					api.minted(), time.Since(start), clock.sleeps(), tc.lasts)
			}
		})
	}
}
