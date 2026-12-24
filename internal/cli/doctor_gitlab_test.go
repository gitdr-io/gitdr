package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"testing"
)

// `gitdr doctor` with a GitLab source, end to end, against a fake GitLab. Up to v0.1.28 it said
// "installation token minted" about any token at all, and asked nobody.

const gitlabToken = "glpat-doctor-test"

// fakeGitLab gives every request the same answer, and keeps what it was asked.
type fakeGitLab struct {
	*httptest.Server
	mu    sync.Mutex
	asked []*http.Request
}

func newFakeGitLab(t *testing.T, h http.HandlerFunc) *fakeGitLab {
	t.Helper()
	g := &fakeGitLab{}
	g.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.asked = append(g.asked, r)
		g.mu.Unlock()
		h(w, r)
	}))
	t.Cleanup(g.Close)
	return g
}

func TestDoctorAsksGitLabWhetherItTakesTheToken(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	const page = "<html><body>please sign in</body></html>"
	for _, tc := range []struct {
		name    string
		answers http.HandlerFunc // nil for an address where nothing listens
		wantOK  bool
		wants   string
	}{
		{"a token it takes", jsonSays(http.StatusOK, `[{"id":7,"path":"api","namespace":{"full_path":"acme"}}]`), true, "access token accepted by 127.0.0.1:"},
		{"a token it refuses", jsonSays(http.StatusUnauthorized, `{"message":"please sign in"}`), false, "refused the access token (401)"},
		{"a token without read_api", jsonSays(http.StatusForbidden, `{"error":"insufficient_scope","error_description":"please sign in"}`), false, "read_api"},
		{"a token that is a member of nothing", jsonSays(http.StatusOK, `[]`), false, "member of no project"},
		{"a page where the list belongs", says(http.StatusOK, "text/html", page), false, "source.baseURL"},
		{"no API at that address", says(http.StatusNotFound, "text/html", page), false, "source.baseURL"},
		{"a server that is down", says(http.StatusBadGateway, "text/html", page), false, "502"},
		{"nobody there", nil, false, "connection refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doctorEnv(t)
			t.Setenv("GITDR_GITLAB_TOKEN", gitlabToken)
			base := "http://" + refusingAddr(t)
			var gitlab *fakeGitLab
			if tc.answers != nil {
				gitlab = newFakeGitLab(t, tc.answers)
				base = gitlab.URL
			}
			cfg := bucketConfig(t, newDoctorStore(t).URL, "source:\n  type: gitlab\n  baseURL: "+base+"\n")
			code, out, stderr := runDoctorCLI(context.Background(), t, "-config", cfg, "-output", "json")

			rep := decodeDoctor(t, out)
			c := rep.check(t, "source auth")
			if c.OK != tc.wantOK || !strings.Contains(c.Detail, tc.wants) {
				t.Errorf("source auth: ok %v, %q; want ok %v and %q", c.OK, c.Detail, tc.wantOK, tc.wants)
			}
			if wantCode := map[bool]int{true: 0, false: 1}[tc.wantOK]; code != wantCode || rep.OK != tc.wantOK {
				t.Errorf("exit %d and ok %v, want %d and %v\n%s", code, rep.OK, wantCode, tc.wantOK, out)
			}
			if strings.Contains(c.Detail, "please sign in") {
				t.Errorf("the detail repeats what the server wrote: %q", c.Detail)
			}
			if strings.Contains(out+stderr, gitlabToken) {
				t.Errorf("the token was printed:\n%s\n%s", out, stderr)
			}
			if gitlab == nil {
				return
			}
			gitlab.mu.Lock()
			defer gitlab.mu.Unlock()
			if len(gitlab.asked) != 1 {
				t.Fatalf("doctor asked GitLab %d times, want once", len(gitlab.asked))
			}
			// The listing a backup begins with, cut to one project. Without membership GitLab lists
			// the public projects too, and would to a token that can read nothing else.
			r := gitlab.asked[0]
			if q := r.URL.Query(); r.Method != http.MethodGet || r.URL.Path != "/api/v4/projects" || q.Get("membership") != "true" || q.Get("per_page") != "1" {
				t.Errorf("doctor asked %s %s", r.Method, r.URL)
			}
			if r.Header.Get("PRIVATE-TOKEN") != gitlabToken {
				t.Error("the request did not carry the token")
			}
		})
	}
}
