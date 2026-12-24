// Package gitlab implements the read-only Source for GitLab.com and self-managed
// GitLab. Auth is a read-scoped access token (project, group, or personal). It has no
// mutating operations.
package gitlab

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitdr.io/gitdr/internal/source"
)

// Options configures the GitLab source.
type Options struct {
	BaseURL string // empty = gitlab.com; self-managed: https://gitlab.example.com
	Token   string // read-scoped access token
}

// requestTimeout is the most one API request may take, its answer included. GitLab ends a request after a
// minute unless its administrator allowed more, and client-go waits for an answer for ever.
const requestTimeout = 5 * time.Minute

// Source is a read-only GitLab backend.
type Source struct {
	client *gitlab.Client
	token  string
	host   string
	logger *slog.Logger
	sleep  func(context.Context, time.Duration) error
}

var (
	_ source.Source    = (*Source)(nil)
	_ source.GitAuther = (*Source)(nil)
)

// New builds a GitLab source from a read-scoped access token.
func New(opts Options, logger *slog.Logger) (*Source, error) {
	return newSource(opts, logger, nil)
}

// newSource is New over a given transport, which is how the tests reach a TLS server whose
// certificate the default transport would refuse. A nil base is the one client-go built.
func newSource(opts Options, logger *slog.Logger, base http.RoundTripper) (*Source, error) {
	if strings.TrimSpace(opts.Token) == "" {
		return nil, errors.New("gitlab: access token is required")
	}
	if logger == nil {
		logger = slog.Default()
	}
	clientOpts := []gitlab.ClientOptionFunc{gitlab.WithCustomRetry(retryAnswer)}
	host := "gitlab.com"
	if opts.BaseURL != "" {
		clientOpts = append(clientOpts, gitlab.WithBaseURL(opts.BaseURL))
		host = hostFromURL(opts.BaseURL)
	}
	client, err := gitlab.NewClient(opts.Token, clientOpts...)
	if err != nil {
		return nil, fmt.Errorf("gitlab: new client: %w", err)
	}
	// Every request goes through the http.Client client-go built, so the rules go on its transport:
	// a redirect never leaves TLS, never leaves the API, and the token stays on the API.
	hc := client.HTTPClient()
	if base == nil {
		base = hc.Transport
	}
	if base == nil {
		base = http.DefaultTransport
	}
	api := client.BaseURL()
	hc.Transport = source.KeepTLS(source.StayOnAPI(api, &apiOnly{next: base, scheme: api.Scheme, host: api.Host}))
	hc.Timeout = requestTimeout
	return &Source{client: client, token: opts.Token, host: host, logger: logger, sleep: source.Sleep}, nil
}

// call sends one API request through fn, and sends it again when the connection broke off before the
// whole answer came; see source.BrokeOff and source.WaitToRetry. client-go cannot, for an answer cut half
// way: it decodes one after it is done trying. A 429 and a 5xx stay with it (retryAnswer), and what it
// gives up on comes back as it is.
func (s *Source) call(ctx context.Context, fn func() error) error {
	for failed := 1; ; failed++ {
		err := source.ScrubRedirect(fn())
		broke := source.BrokeOff(ctx, "GitLab", err)
		if broke == nil {
			return err
		}
		if err := source.WaitToRetry(ctx, failed, broke, s.sleep, s.logger); err != nil {
			return err
		}
	}
}

// retryAnswer is client-go's own rule for which answers to ask for again, a 429 and a 5xx that is not
// 501. Its rule for a connection it could not make is left out, because call has one: with both, a GitLab
// that is down was dialled six times in each of four tries.
func retryAnswer(ctx context.Context, resp *http.Response, err error) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err != nil {
		return false, nil
	}
	return resp.StatusCode == http.StatusTooManyRequests ||
		resp.StatusCode >= http.StatusInternalServerError && resp.StatusCode != http.StatusNotImplemented, nil
}

// apiOnly keeps the token on requests to the API base's scheme and host, and takes it off every
// other request.
//
// client-go puts the token on the request before Go's client sends it, and on a redirect Go's
// client copies the first request's headers onto the next, leaving out only Authorization and
// cookies, and those only on the way to another domain. So up to v0.1.24 PRIVATE-TOKEN followed a
// redirect anywhere, plain http included. A redirect off the API no longer gets this far, the
// source refuses it first (source.StayOnAPI), and this is the rule that would hold if one did: a
// request for anywhere but the API keeps only the headers in offAPIHeaders. They are a list of what
// may go rather than of the headers client-go puts a token in (PRIVATE-TOKEN, JOB-TOKEN and
// Authorization in v3.29), so a header a later version adds cannot follow either.
type apiOnly struct {
	next http.RoundTripper
	// scheme and host are compared with the request's exactly, port included, as client-go
	// compares them before it builds a request at all. An empty host matches nothing.
	scheme, host string
}

// offAPIHeaders are the headers a request keeps when it goes anywhere but the API. Neither carries
// a credential.
var offAPIHeaders = map[string]bool{"Accept": true, "User-Agent": true}

func (t *apiOnly) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.host != "" && req.URL.Scheme == t.scheme && req.URL.Host == t.host {
		return t.next.RoundTrip(req)
	}
	// A RoundTripper must not modify the request it was given.
	out := req.Clone(req.Context())
	for name := range out.Header {
		if !offAPIHeaders[name] {
			delete(out.Header, name)
		}
	}
	return t.next.RoundTrip(out)
}

// ListRepos returns projects the token can access, filtered. Each page goes through call.
func (s *Source) ListRepos(ctx context.Context, f source.Filter) ([]source.Repo, error) {
	opt := &gitlab.ListProjectsOptions{
		ListOptions: gitlab.ListOptions{PerPage: 100},
		Membership:  new(true),
	}
	var out []source.Repo
	for {
		var projects []*gitlab.Project
		var resp *gitlab.Response
		err := s.call(ctx, func() error {
			var err error
			projects, resp, err = s.client.Projects.ListProjects(opt, gitlab.WithContext(ctx))
			return err
		})
		if err != nil {
			return nil, fmt.Errorf("gitlab: list projects: %w", err)
		}
		for _, p := range projects {
			repo := s.toRepo(p)
			if keep(repo, f) {
				out = append(out, repo)
			}
		}
		if resp.NextPage == 0 {
			break
		}
		opt.Page = resp.NextPage
	}
	return out, nil
}

// CheckAccess makes one API request with the token, for the first of the projects a backup would list,
// and returns the host that took it. It is how doctor tests a token: GitAuthHeader only writes it out
// again, whatever it is worth.
//
// It asks once, where a backup asks again after a broken connection, a 5xx or a rate limit. An answer is
// told by its status and never quoted, since an address nobody has checked yet can answer with any page,
// of any length.
func (s *Source) CheckAccess(ctx context.Context) (string, error) {
	once := func(context.Context, *http.Response, error) (bool, error) { return false, nil }
	projects, resp, err := s.client.Projects.ListProjects(&gitlab.ListProjectsOptions{
		ListOptions: gitlab.ListOptions{PerPage: 1},
		Membership:  new(true),
	}, gitlab.WithContext(ctx), gitlab.WithRequestRetry(once))
	if resp == nil || ctx.Err() != nil {
		return "", fmt.Errorf("gitlab: asking %s for its projects: %w", s.host, source.ScrubRedirect(err))
	}
	switch status := resp.StatusCode; {
	case err == nil && len(projects) > 0:
		return s.host, nil
	case err == nil:
		return "", fmt.Errorf("gitlab: %s took the access token, which is a member of no project, so there is nothing to back up", s.host)
	case status == http.StatusUnauthorized:
		return "", fmt.Errorf("gitlab: %s refused the access token (401): it is wrong, expired or revoked", s.host)
	case status == http.StatusForbidden:
		return "", fmt.Errorf("gitlab: %s will not list projects for this access token (403): check that it has the read_api scope", s.host)
	case status == http.StatusOK, status == http.StatusNotFound:
		return "", fmt.Errorf("gitlab: %s did not answer as the GitLab API does: check source.baseURL", s.host)
	default:
		return "", fmt.Errorf("gitlab: %s answered %d when asked for its projects", s.host, status)
	}
}

// CloneURL returns the HTTPS clone URL (no embedded credentials).
func (s *Source) CloneURL(_ context.Context, r source.Repo) (string, error) {
	if r.CloneURL != "" {
		return r.CloneURL, nil
	}
	return fmt.Sprintf("https://%s/%s/%s.git", s.host, r.Owner, r.Name), nil
}

// GitAuthHeader returns the token as Basic auth (username oauth2) for git over HTTPS,
// injected into git via env so it never hits argv.
func (s *Source) GitAuthHeader(_ context.Context) (string, error) {
	cred := base64.StdEncoding.EncodeToString([]byte("oauth2:" + s.token))
	return "Authorization: Basic " + cred, nil
}

func (s *Source) toRepo(p *gitlab.Project) source.Repo {
	owner := ""
	if p.Namespace != nil {
		owner = p.Namespace.FullPath
	}
	return source.Repo{
		Host:          s.host,
		Owner:         owner,
		Name:          p.Path,
		CloneURL:      p.HTTPURLToRepo,
		DefaultBranch: p.DefaultBranch,
		Archived:      p.Archived,
	}
}

// keep applies the include/exclude filter. Exclude wins; empty Include keeps all.
func keep(r source.Repo, f source.Filter) bool {
	for _, ex := range f.Exclude {
		if matches(ex, r) {
			return false
		}
	}
	if len(f.Include) == 0 {
		return true
	}
	for _, in := range f.Include {
		if matches(in, r) {
			return true
		}
	}
	return false
}

// matches a repo against a glob (e.g. "group/*") on slug or name, else exact (ci).
func matches(pat string, r source.Repo) bool {
	if ok, _ := path.Match(pat, r.Slug()); ok {
		return true
	}
	if ok, _ := path.Match(pat, r.Name); ok {
		return true
	}
	return strings.EqualFold(pat, r.Slug()) || strings.EqualFold(pat, r.Name)
}

func hostFromURL(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Host
	}
	return "gitlab.com"
}
