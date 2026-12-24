package gitlab

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"gitdr.io/gitdr/internal/memnet"
	"gitdr.io/gitdr/internal/source"
)

// An answer that breaks off is asked for again, by the GitHub source's rule. client-go tries again by
// itself after a 429, a 5xx and a connection it could not make, and after nothing else: it decodes an
// answer once it is done trying, so up to v0.1.28 one that was cut half way failed the repository, or
// the run when it was the list. And it waits for an answer for ever, so one that never came held the run.
//
// The requests go over a network in memory, where the five minutes a quiet server is given take no time and
// nothing else can use them up.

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

// half sends the first half of body, and nothing of the rest.
func half(w http.ResponseWriter, body string) {
	_, _ = io.WriteString(w, body[:len(body)/2])
	_ = http.NewResponseController(w).Flush()
}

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
		half(w, body)
		panic(http.ErrAbortHandler)
	}},
	{"cut, in chunks", true, 0, func(w http.ResponseWriter, _ *http.Request, body string) {
		half(w, body)
		panic(http.ErrAbortHandler)
	}},
	{"cut, with no length to miss", true, 0, func(w http.ResponseWriter, _ *http.Request, body string) {
		conn := hijacked(w)
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nConnection: close\r\n\r\n"+body[:len(body)/2])
		_ = conn.Close()
	}},
	{"hung up", true, 0, func(w http.ResponseWriter, _ *http.Request, _ string) { _ = hijacked(w).Close() }},
	{"reset", false, 0, func(w http.ResponseWriter, _ *http.Request, _ string) { _ = hijacked(w).Reset() }},
	{"quiet from the start", false, 5 * time.Minute, func(_ http.ResponseWriter, r *http.Request, _ string) { <-r.Context().Done() }},
	{"quiet half way", false, 5 * time.Minute, func(w http.ResponseWriter, r *http.Request, body string) {
		half(w, body)
		<-r.Context().Done()
	}},
}

// fakeGitLab answers as GitLab does for two projects on two pages, a and b, and for a's metadata, with
// one issue. breaks says what else becomes of the n-th request to a path; nil answers it whole.
type fakeGitLab struct {
	*httptest.Server
	network *memnet.Network
	mu      sync.Mutex
	asked   map[string]int // requests by path, or by path and page for the list of projects
}

func newFakeGitLab(t *testing.T, breaks func(path string, n int) breakage) *fakeGitLab {
	t.Helper()
	f := &fakeGitLab{network: memnet.New(), asked: map[string]int{}}
	f.Server = &httptest.Server{Listener: f.network, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, page := strings.TrimPrefix(r.URL.Path, "/api/v4"), r.URL.Query().Get("page")
		w.Header().Set("Content-Type", "application/json")
		body := `[]`
		switch path {
		case "/projects":
			name := "b"
			if page == "" {
				name = "a"
				w.Header().Set("X-Next-Page", "2")
			} else {
				path += "?page=" + page
			}
			body = `[{"path":"` + name + `","namespace":{"full_path":"mygroup"}}]`
		case "/projects/mygroup/a":
			body = `{"path":"a","description":"the one with the broken window"}`
		case "/projects/mygroup/a/issues":
			body = `[{"iid":7,"title":"broken window"}]`
		}
		f.mu.Lock()
		n := f.asked[path]
		f.asked[path]++
		f.mu.Unlock()
		if do := breaks(path, n); do != nil {
			do(w, r, body)
			return
		}
		_, _ = io.WriteString(w, body)
	})}}
	f.Start()
	t.Cleanup(f.Close)
	return f
}

func (f *fakeGitLab) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.asked[path]
}

// naps are the waits a source would have made, which a test does not sit through.
type naps struct {
	mu   sync.Mutex
	list []time.Duration
}

func (n *naps) sleep(ctx context.Context, d time.Duration) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.list = append(n.list, d)
	return ctx.Err()
}

func (n *naps) all() []time.Duration {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]time.Duration(nil), n.list...)
}

// source is one over f, with a connection to every request. On one it kept, Go's client sends a request
// again by itself when the server hangs up before it answers, and that would be counted here.
func (f *fakeGitLab) source(t *testing.T) (*Source, *naps) {
	t.Helper()
	return sourceOver(t, f.URL, &http.Transport{DialContext: f.network.DialContext, DisableKeepAlives: true})
}

// sourceOver is a source for the GitLab at url over tr, that naps instead of waiting.
func sourceOver(t *testing.T, url string, tr http.RoundTripper) (*Source, *naps) {
	t.Helper()
	s, err := newSource(Options{BaseURL: url, Token: glCanary(t)}, nil, tr)
	if err != nil {
		t.Fatal(err)
	}
	n := &naps{}
	s.sleep = n.sleep
	return s, n
}

// brokenCalls are the requests a run makes of GitLab: a page of the list, a project, and a list of what
// belongs to it.
var brokenCalls = []struct {
	name, path string
	run        func(ctx context.Context, s *Source) (string, error) // what it got, in a line
	want       string
}{
	{"the list", "/projects?page=2", listed, "mygroup/a,mygroup/b"},
	{"the project", "/projects/mygroup/a", described, "the one with the broken window: broken window"},
	{"its issues", "/projects/mygroup/a/issues", described, "the one with the broken window: broken window"},
}

func listed(ctx context.Context, s *Source) (string, error) {
	repos, err := s.ListRepos(ctx, source.Filter{})
	slugs := make([]string, len(repos))
	for i, r := range repos {
		slugs[i] = r.Slug()
	}
	return strings.Join(slugs, ","), err
}

func described(ctx context.Context, s *Source) (string, error) {
	b, err := s.FetchMetadata(ctx, source.Repo{Host: "gitlab.com", Owner: "mygroup", Name: "a"})
	if err != nil {
		return "", err
	}
	var doc struct {
		Project struct{ Description string }
		Issues  []struct{ Title string }
	}
	err = json.Unmarshal(b, &doc)
	got := doc.Project.Description + ":"
	for _, issue := range doc.Issues {
		got += " " + issue.Title
	}
	return got, err
}

func TestABrokenConnectionIsTriedAgain(t *testing.T) {
	for _, call := range brokenCalls {
		for _, tc := range breakages {
			for _, breaksOff := range []int{2, 100} {
				name := call.name + ", " + tc.name + map[int]string{2: ", twice", 100: ", every time"}[breaksOff]
				memnet.Run(t, name, func(t *testing.T) {
					api := newFakeGitLab(t, func(path string, n int) breakage {
						if path == call.path && n < breaksOff {
							return tc.do
						}
						return nil
					})
					s, waits := api.source(t)

					start := time.Now()
					got, err := call.run(context.Background(), s)
					asked, slept := api.count(call.path), waits.all()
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

// assertBrokeOff fails unless err tells a person that the connection to GitLab broke off, and tells the
// pipeline that the next run will probably get through.
func assertBrokeOff(t *testing.T, err error, bare bool) {
	t.Helper()
	const words = "the connection to GitLab broke off before the whole answer came"
	if err == nil || !strings.Contains(err.Error(), words) || strings.Contains(err.Error(), "EOF") {
		t.Errorf("the error is %v; want it to say %q and nothing of an EOF", err, words)
	} else if bare != strings.HasSuffix(err.Error(), words) {
		t.Errorf("the error is %v; want a reason after the words: %v", err, !bare)
	}
	if !errors.Is(err, source.ErrTransient) {
		t.Errorf("not marked transient: %v", err)
	}
}

// A host that cannot be reached is tried as often as any other break, four times. client-go would try it
// six times inside each of those.
func TestAHostThatCannotBeReachedIsTriedAgain(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		tries int32
		says  string
	}{
		{"refused", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}, 4, "connection refused"},
		{"a name that does not resolve for now", &net.OpError{Op: "dial", Net: "tcp",
			Err: &net.DNSError{Err: "server misbehaving", Name: "gitlab.example.com", IsTemporary: true}}, 4, "server misbehaving"},
		{"a name that does not exist", &net.OpError{Op: "dial", Net: "tcp",
			Err: &net.DNSError{Err: "no such host", Name: "gitlab.example.com", IsNotFound: true}}, 1, "no such host"},
		// An error with no type, only Go's words, which client-go must leave alone.
		{"a connection that died before its first request", errors.New("http2: client conn could not be established"), 4, "broke off"},
	} {
		memnet.Run(t, tc.name, func(t *testing.T) {
			var dials atomic.Int32
			s, waits := sourceOver(t, "http://gitlab.example.com", &http.Transport{
				DialContext: func(context.Context, string, string) (net.Conn, error) {
					dials.Add(1)
					return nil, tc.err
				},
			})
			_, err := listed(context.Background(), s)
			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Errorf("ListRepos = %v, want it to say %q", err, tc.says)
			}
			if n := dials.Load(); n != tc.tries || len(waits.all()) != int(tc.tries)-1 {
				t.Errorf("dialled %d times and waited %v, want %d times", n, waits.all(), tc.tries)
			}
			if got, want := errors.Is(err, source.ErrTransient), tc.tries > 1; got != want {
				t.Errorf("transient = %v, want %v: %v", got, want, err)
			}
		})
	}
}

// What client-go tries again for an answer it still does: a 5xx, and a 429 until the limit has lifted.
func TestA5xxAndARateLimitAreLeftToClientGo(t *testing.T) {
	for _, status := range []int{http.StatusBadGateway, http.StatusTooManyRequests} {
		memnet.Run(t, http.StatusText(status), func(t *testing.T) {
			api := newFakeGitLab(t, func(path string, n int) breakage {
				if path == "/projects?page=2" && n == 0 {
					return func(w http.ResponseWriter, _ *http.Request, _ string) { w.WriteHeader(status) }
				}
				return nil
			})
			s, waits := api.source(t)
			if got, err := listed(context.Background(), s); err != nil || got != "mygroup/a,mygroup/b" {
				t.Errorf("ListRepos = %q, %v; want both projects", got, err)
			}
			if n := api.count("/projects?page=2"); n != 2 || len(waits.all()) != 0 {
				t.Errorf("asked %d times, and gitdr waited %v of its own; want twice and nothing", n, waits.all())
			}
		})
	}
}

// What asking again would not change comes back at once, and is not taken for a failure that will pass:
// an answer that came whole and is not GitLab's, and a server whose certificate gitdr does not trust.
// A redirect it refuses is TestARedirectNeverTakesTheTokenOffTheAPI's.
func TestAWholeAnswerAndARefusedCertificateAreNotTriedAgain(t *testing.T) {
	for _, tc := range []struct{ name, body, says string }{
		{"a page", "<html><body>sign in</body></html>", "invalid character"},
		{"JSON that is no list", `"soon"`, "cannot unmarshal"},
		{"nothing at all", "", "EOF"},
	} {
		memnet.Run(t, tc.name, func(t *testing.T) {
			api := newFakeGitLab(t, func(string, int) breakage {
				return func(w http.ResponseWriter, _ *http.Request, _ string) { _, _ = io.WriteString(w, tc.body) }
			})
			s, waits := api.source(t)
			_, err := listed(context.Background(), s)
			if err == nil || !strings.Contains(err.Error(), tc.says) || errors.Is(err, source.ErrTransient) {
				t.Errorf("ListRepos = %v; want it to say %q and not be transient", err, tc.says)
			}
			if n := api.count("/projects"); n != 1 || len(waits.all()) != 0 {
				t.Errorf("asked %d times and waited %v, want one request and no wait", n, waits.all())
			}
		})
	}
	t.Run("a certificate from nobody gitdr trusts", func(t *testing.T) {
		srv := httptest.NewUnstartedServer(http.NotFoundHandler())
		srv.Config.ErrorLog = log.New(io.Discard, "", 0) // it complains of the client that hung up
		srv.StartTLS()
		t.Cleanup(srv.Close)
		s, waits := sourceOver(t, srv.URL, &http.Transport{})
		_, err := listed(context.Background(), s)
		if err == nil || !strings.Contains(err.Error(), "certificate") || errors.Is(err, source.ErrTransient) || len(waits.all()) != 0 {
			t.Errorf("ListRepos = %v after %v; want the certificate refused at once", err, waits.all())
		}
	})
}

// A run that was stopped does not go on trying, whether it was waiting for an answer or for the time to
// ask again.
func TestAStoppedRunDoesNotTryAgain(t *testing.T) {
	for _, duringTheWait := range []bool{false, true} {
		memnet.Run(t, map[bool]string{false: "while the answer was coming", true: "while it waited"}[duringTheWait], func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			api := newFakeGitLab(t, func(string, int) breakage {
				return func(w http.ResponseWriter, r *http.Request, body string) {
					if duringTheWait {
						breakages[0].do(w, r, body)
					}
					cancel()
					<-r.Context().Done()
				}
			})
			s, _ := api.source(t)
			s.sleep = func(ctx context.Context, _ time.Duration) error {
				cancel()
				<-ctx.Done()
				return ctx.Err()
			}
			_, err := listed(ctx, s)
			if !errors.Is(err, context.Canceled) {
				t.Errorf("ListRepos = %v, want context.Canceled", err)
			}
			if err != nil && !duringTheWait && strings.Contains(err.Error(), "broke off") {
				t.Errorf("the error blames the connection for a run that was stopped: %v", err)
			}
			if n := api.count("/projects"); n != 1 {
				t.Errorf("asked %d times, want the one that was out when the run was stopped", n)
			}
		})
	}
}
