// Package gitexec wraps the system git binary. gitdr shells out to real git for
// faithful clone/bundle semantics (and later git-lfs). Auth is injected via
// GIT_CONFIG_* env, scoped to the clone host, so tokens never reach argv, and git
// gets no other part of gitdr's environment than what passedThrough names.
package gitexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Git runs git subcommands.
type Git struct {
	bin     string
	logger  *slog.Logger
	maxFile int64 // WithMaxFile
}

// New returns a Git runner. A nil logger falls back to slog.Default().
func New(logger *slog.Logger) *Git {
	if logger == nil {
		logger = slog.Default()
	}
	return &Git{bin: "git", logger: logger}
}

// Options configures a git invocation.
type Options struct {
	// AuthHeader, if set, is sent as an HTTP Authorization header (e.g.
	// "Authorization: Basic ...") scoped to the clone host, via env not argv.
	AuthHeader string
	// MaxLFSBytes is the most the LFS objects a fetch leaves in the repository may take together,
	// the ones that were there before it included. Zero is no limit.
	MaxLFSBytes int64
}

type gitConfig struct{ key, value string }

// CloneMirror runs `git clone --mirror url dir`.
func (g *Git) CloneMirror(ctx context.Context, repoURL, dir string, opts Options) error {
	var cfg []gitConfig
	if opts.AuthHeader != "" {
		cfg = append(cfg, gitConfig{key: extraHeaderKey(repoURL), value: opts.AuthHeader})
	}
	return g.run(ctx, "", cfg, "clone", "--mirror", "--quiet", "--", repoURL, dir)
}

// HasRefs reports whether repoDir contains at least one ref.
//
// A repository created and never pushed to has none, and `git bundle create` refuses to write
// an empty bundle: "fatal: Refusing to create empty bundle." Without this check that refusal
// reads as a failed repository, and one unused project in an organisation is enough to make
// every backup of it fail for ever.
//
// Asked of the local mirror rather than the provider's API, because it is the state that
// actually matters: a clone that produced no refs is what bundling has to cope with, whatever
// the API said. `git clone --mirror` fails loudly on a partial fetch, so zero refs after a
// successful clone means the remote genuinely has none.
func (g *Git) HasRefs(ctx context.Context, repoDir string) (bool, error) {
	out, err := g.output(ctx, repoDir, "for-each-ref", "--count=1", "--format=%(refname)")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(out) != "", nil
}

// BundleAll bundles every ref in repoDir, and HEAD when it resolves there, so `git clone
// <bundle>` checks out the default branch on restore.
//
// HEAD only when it resolves. Changed in v0.1.23. In a mirror whose HEAD names a branch that does
// not exist, a default branch renamed or deleted, or an empty default beside other branches, git
// finds no revision called HEAD and, run in the mirror, takes it for the path of the mirror's own
// HEAD file. No commit touches that path, so every branch was left out: the bundle held the
// annotated tags alone, or nothing, which git refuses to write. Such a repository failed every
// night, and up to v0.1.22 the tags-alone bundle was stored as a good copy. Without HEAD the bundle
// says what the source says, that there is no default branch: it declares every ref and no HEAD,
// which is what the copy records of the mirror (MirrorRefs), and a clone of it checks no branch
// out. Restore and drill take it as it is (SPEC §7).
//
// The "--" ends the revisions, so nothing here is ever read as a path: a HEAD that stopped
// resolving after the check would fail the bundle as a bad revision instead of narrowing it.
func (g *Git) BundleAll(ctx context.Context, repoDir, bundlePath string) error {
	args := []string{"bundle", "create", bundlePath, "--all"}
	_, resolves, err := g.head(ctx, repoDir)
	if err != nil {
		return err
	}
	if resolves {
		args = append(args, "HEAD")
	}
	return g.run(ctx, repoDir, nil, append(args, "--")...)
}

// scratchBundleRepo creates an empty repository to read a bundle from, and returns it with
// an absolute path to the bundle and a cleanup function.
//
// `git bundle verify` refuses to run outside a repository — "need a repository to verify a
// bundle" — because it checks the bundle's prerequisites against an object store, and wants
// one even when, as here, the bundle is self-contained and there is nothing to check
// against. Calling it with no working directory, and so with the process's own, is the bug
// that broke every restore gitdr shipped before v0.1.11: the tests ran inside this
// repository and passed, the container runs at / and failed.
//
// `git bundle list-heads` does not need a repository. It reads the header and never touches
// the object store; checked against git 2.32, 2.36, 2.45, 2.54 and 2.55, and against
// builtin/bundle.c, where the have_repository guard is on verify alone. It is routed through
// here anyway so that reading a bundle has one rule rather than two. The cost is a temporary
// directory and a `git init --bare`; the alternative is a restore path whose correctness
// depends on which subcommand happens to require setup_git_directory, re-established by hand
// on every git upgrade.
//
// The bundle path is made absolute because these commands run with the scratch repository as
// their working directory, where a relative path would resolve somewhere else entirely.
func (g *Git) scratchBundleRepo(ctx context.Context, bundlePath string) (dir, abs string, cleanup func(), err error) {
	scratch, cleanup, err := g.scratchRepo(ctx)
	if err != nil {
		return "", "", nil, err
	}
	abs, err = filepath.Abs(bundlePath)
	if err != nil {
		cleanup()
		return "", "", nil, fmt.Errorf("bundle path: %w", err)
	}
	return scratch, abs, cleanup, nil
}

// scratchRepo creates an empty repository, and returns it with a cleanup to defer.
func (g *Git) scratchRepo(ctx context.Context) (dir string, cleanup func(), err error) {
	scratch, err := os.MkdirTemp("", "gitdr-scratch-")
	if err != nil {
		return "", nil, fmt.Errorf("scratch repo: %w", err)
	}
	cleanup = func() { _ = os.RemoveAll(scratch) }
	if err := g.run(ctx, "", nil, "init", "--quiet", "--bare", scratch); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("scratch repo: %w", err)
	}
	return scratch, cleanup, nil
}

// BundleVerify runs `git bundle verify bundlePath` from a scratch repository.
//
// It reads the bundle's header — format, prerequisites, refs — and stops, so it is a
// structural check and not an integrity one. Integrity is the SHA-256 the restore path
// compares against the sidecar and the signed manifest before git is asked anything.
func (g *Git) BundleVerify(ctx context.Context, bundlePath string) error {
	scratch, abs, cleanup, err := g.scratchBundleRepo(ctx, bundlePath)
	if err != nil {
		return err
	}
	defer cleanup()
	return g.run(ctx, scratch, nil, "bundle", "verify", abs)
}

// BundleRef is one entry from a bundle's header: a name the bundle declares and the object
// it points at.
type BundleRef struct {
	// Name is a full ref name such as "refs/heads/main" or "refs/tags/v1", or the literal
	// "HEAD". A bundle BundleAll writes carries a HEAD entry when HEAD resolves where it was
	// written, and it is not a ref any repository stores under refs/; callers normalise it.
	Name string
	// OID is the object the bundle declares for Name, exactly as recorded. For an annotated
	// tag this is the tag object, not the commit it peels to.
	OID string
}

// BundleHeads returns the ref-to-object map the bundle itself declares.
//
// This is the other half of the restore proof. The signed manifest fixes the bundle's bytes;
// this says which refs those bytes claim to carry. Because git is content-addressed, a
// commit id transitively covers its tree, its blobs and its whole ancestry, so comparing
// these against the refs a restored repository actually has is not a sample of the history,
// it is exact equality of it.
func (g *Git) BundleHeads(ctx context.Context, bundlePath string) ([]BundleRef, error) {
	scratch, abs, cleanup, err := g.scratchBundleRepo(ctx, bundlePath)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	out, err := g.output(ctx, scratch, "bundle", "list-heads", abs)
	if err != nil {
		return nil, fmt.Errorf("list bundle heads: %w", err)
	}
	return parseBundleHeads(out)
}

// parseBundleHeads reads `git bundle list-heads` output: one "<oid> <name>" per line.
//
// A line it cannot read is an error rather than a line to skip. Skipping would drop a ref
// from the declared set, and a ref that is never declared is a ref the comparison can never
// find missing — silently narrowing the proof to whatever happened to parse.
func parseBundleHeads(out string) ([]BundleRef, error) {
	var refs []BundleRef
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		oid, name, err := parseOIDName(line)
		if err != nil {
			return nil, fmt.Errorf("unreadable bundle header line: %w", err)
		}
		refs = append(refs, BundleRef{Name: name, OID: oid})
	}
	return refs, nil
}

// parseOIDName splits one "<oid> <name>" line, as both `bundle list-heads` and the
// for-each-ref format below produce.
//
// Exactly two fields, because a ref name can hold neither whitespace nor a control character
// — git check-ref-format forbids both — so a third field means the line is not the line it
// was taken for. Splitting on the first space alone would turn "aa11 refs/heads/main junk"
// into a ref named "refs/heads/main junk", inventing a ref that no repository can have and
// then reporting it missing.
//
// Control characters are refused for a second reason: these names are printed to a terminal
// and put into error messages, and with no public key configured the bundle they came from
// is unauthenticated. An escape sequence in a ref name is a way to write on top of the line
// that says how many refs matched.
func parseOIDName(line string) (oid, name string, err error) {
	fields := strings.Fields(line)
	if len(fields) != 2 {
		return "", "", fmt.Errorf("want %q, got %d fields in %q", "<oid> <ref>", len(fields), line)
	}
	oid, name = fields[0], fields[1]
	if !isHex(oid) {
		return "", "", fmt.Errorf("object id %q is not hexadecimal", oid)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return "", "", fmt.Errorf("ref name %q contains a control character", name)
		}
	}
	return oid, name, nil
}

// isHex reports whether s is a plausible object id: non-empty and hex throughout. Length is
// not pinned, so sha256-object-format repositories are read the same way.
func isHex(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'f', r >= 'A' && r <= 'F':
		default:
			return false
		}
	}
	return true
}

// ListRefs returns every ref in repoDir mapped to the object it points at.
//
// %(objectname) is the ref's own target and not the peeled one. A bundle header records an
// annotated tag as its tag object, so the two compare directly; peeling here
// (%(*objectname)) would compare a tag against the commit under it and accept a repository
// whose tag object had been replaced with a different one over the same commit.
func (g *Git) ListRefs(ctx context.Context, repoDir string) (map[string]string, error) {
	out, err := g.output(ctx, repoDir, "for-each-ref", "--format=%(objectname) %(refname)")
	if err != nil {
		return nil, fmt.Errorf("list refs: %w", err)
	}
	refs := make(map[string]string)
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		oid, name, err := parseOIDName(line)
		if err != nil {
			return nil, fmt.Errorf("unreadable ref line: %w", err)
		}
		refs[name] = oid
	}
	return refs, nil
}

// LsRemote asks the remote what refs it has, without cloning anything.
//
// This is the cheap half of not rewriting a repository that has not changed. One network
// round trip, no objects transferred, no working tree, and the answer is the same shape
// ListRefs returns for a local repository.
//
// `--symref` is deliberately absent: the symbolic target of HEAD is a property of the
// remote's configuration and not of its history, so a repository whose default branch was
// renamed with no commits since has not changed in any sense that matters to a backup, and
// including it would force a full rewrite of every repository in an organisation the day
// somebody renames master to main.
//
// The peeled `^{}` lines are dropped for the reason ListRefs does not peel: an annotated tag
// compares as its tag object, so a tag object swapped over the same commit is a change.
func (g *Git) LsRemote(ctx context.Context, repoURL string, opts Options) (map[string]string, error) {
	var cfg []gitConfig
	if opts.AuthHeader != "" {
		cfg = append(cfg, gitConfig{key: extraHeaderKey(repoURL), value: opts.AuthHeader})
	}
	out, err := g.outputCfg(ctx, "", cfg, "ls-remote", "--", repoURL)
	if err != nil {
		return nil, fmt.Errorf("ls-remote: %w", err)
	}

	refs := make(map[string]string)
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		// ls-remote is "<oid>\t<name>", where for-each-ref is "<oid> <name>".
		oid, name, found := strings.Cut(strings.TrimSpace(line), "\t")
		if !found {
			return nil, fmt.Errorf("unreadable ls-remote line: %q", line)
		}
		if strings.HasSuffix(name, "^{}") {
			continue
		}
		refs[name] = oid
	}
	return refs, nil
}

// MirrorRefs reads back the refs a clone received: every ref in repoDir, and HEAD when it
// resolves. That is the shape LsRemote returns for the remote the clone was made from, so the two
// compare directly, and what a backup records of a copy is what the next run's listing of the
// source is compared with.
//
// HEAD is read as the object it resolves to, as ls-remote reports it, and left out when it names a
// branch that does not exist, as ls-remote leaves it out. A repository with no commits reads as no
// refs at all rather than as an error. BundleAll leaves HEAD out of the bundle on the same
// condition, so the bundle declares exactly this.
func (g *Git) MirrorRefs(ctx context.Context, repoDir string) (map[string]string, error) {
	refs, err := g.ListRefs(ctx, repoDir)
	if err != nil {
		return nil, err
	}
	head, resolves, err := g.head(ctx, repoDir)
	switch {
	case err != nil:
		return nil, err
	case !resolves:
		return refs, nil
	case !isHex(head):
		return nil, fmt.Errorf("unreadable HEAD %q", head)
	}
	refs["HEAD"] = head
	return refs, nil
}

// HeadResolves reports whether repoDir's HEAD resolves to an object. It does not in a repository
// with no commits, in one whose HEAD names a branch that does not exist, and in a clone of a bundle
// that declares no HEAD, which checks no branch out.
func (g *Git) HeadResolves(ctx context.Context, repoDir string) (bool, error) {
	_, resolves, err := g.head(ctx, repoDir)
	return resolves, err
}

// head reads repoDir's HEAD: what git prints for the object it resolves to, and whether it resolves
// at all. It is the one read of HEAD that BundleAll, MirrorRefs and HeadResolves share, so the
// bundle declares HEAD on exactly the condition the record of the copy holds it.
//
// `rev-parse --verify --quiet` exits 1 and says nothing for a HEAD that names a branch that does
// not exist. Any other failure, such as a directory that is not a repository, is an error, never a
// HEAD that does not resolve.
func (g *Git) head(ctx context.Context, repoDir string) (oid string, resolves bool, err error) {
	out, err := g.output(ctx, repoDir, "rev-parse", "--verify", "--quiet", "HEAD")
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit) && exit.ExitCode() == 1:
		return "", false, nil
	case err != nil:
		return "", false, fmt.Errorf("resolve HEAD: %w", err)
	}
	return strings.TrimSpace(out), true, nil
}

// HeadOID resolves repoDir's HEAD to the object it points at. It fails on a HEAD that does not
// resolve, which a clone of a bundle has when the bundle declares no HEAD and no branch was
// checked out (BundleAll); HeadResolves tells that apart from a failure.
func (g *Git) HeadOID(ctx context.Context, repoDir string) (string, error) {
	out, err := g.output(ctx, repoDir, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return "", fmt.Errorf("resolve HEAD: %w", err)
	}
	oid := strings.TrimSpace(out)
	if !isHex(oid) {
		return "", fmt.Errorf("unreadable HEAD %q", oid)
	}
	return oid, nil
}

// CloneFromBundle restores a repo by cloning from a bundle file.
//
// --origin is pinned rather than left to default. `clone.defaultRemoteName` in an operator's
// ~/.gitconfig renames the remote, and with it the whole refs/remotes/<name>/* namespace that
// a clone files every branch under. That would make the shape of a restore depend on the
// machine it ran on, and the ref comparison — which looks for a declared branch under
// refs/heads/X or refs/remotes/origin/X — report a perfectly good restore as missing every
// branch but one. Same reasoning as the local LFS filters: in a disaster the machine is new,
// and a restore must not depend on how it happens to be configured.
func (g *Git) CloneFromBundle(ctx context.Context, bundlePath, dir string) error {
	return g.run(ctx, "", nil, "clone", "--quiet", "--origin", "origin", "--", bundlePath, dir)
}

// LFSInstallLocal writes the lfs clean/smudge filters into repoDir's own config.
//
// A repository cloned from a bundle has no filter.lfs.* configuration, and without it
// "git lfs checkout" exits 0 and does nothing — the working tree keeps 130-byte pointer
// files. That makes a successful restore depend on whether the operator had already run
// "git lfs install" on the machine, which in a disaster is exactly the machine that is new.
//
// --skip-repo, because a restored copy needs the filters, not the pre-push hook.
func (g *Git) LFSInstallLocal(ctx context.Context, repoDir string) error {
	return g.run(ctx, repoDir, nil, "lfs", "install", "--local", "--skip-repo")
}

// LFSCheckout materializes LFS files in the working tree from local objects (no network).
func (g *Git) LFSCheckout(ctx context.Context, repoDir string) error {
	return g.run(ctx, repoDir, nil, "lfs", "checkout")
}

// output runs git and returns stdout. Same construction and environment as run.
func (g *Git) output(ctx context.Context, workdir string, args ...string) (string, error) {
	return g.outputCfg(ctx, workdir, nil, args...)
}

// outputCfg is output with the credential plumbing run has. The auth header travels in
// GIT_CONFIG_VALUE_n and never on the command line, where `ps` would show it to every other
// process on the machine.
func (g *Git) outputCfg(ctx context.Context, workdir string, cfg []gitConfig, args ...string) (string, error) {
	cmd := g.command(ctx, workdir, cfg, []string{"GIT_TERMINAL_PROMPT=0"}, args)

	var stdout bytes.Buffer
	stderr := &stderrTail{max: stderrKept}
	cmd.Stdout = &stdout
	cmd.Stderr = stderr
	g.logger.Debug("git", "args", args, "dir", workdir)
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, stderr)
	}
	return stdout.String(), nil
}

func (g *Git) run(ctx context.Context, workdir string, cfg []gitConfig, args ...string) error {
	cmd := g.command(ctx, workdir, cfg, []string{
		"GIT_TERMINAL_PROMPT=0", // never block on a credential prompt
		"GIT_LFS_SKIP_SMUDGE=1", // LFS is fetched explicitly later (M2)
	}, args)

	stderr := &stderrTail{max: stderrKept}
	cmd.Stderr = stderr
	g.logger.Debug("git", "args", args, "dir", workdir) // args carry no secrets by construction
	if err := cmd.Run(); err != nil {
		if g.maxFile > 0 && hitMaxFile(stderr.String()) {
			err = &TooLargeError{Wrote: g.maxFile, Most: g.maxFile}
		}
		return fmt.Errorf("git %s: %w: %s", args[0], err, stderr)
	}
	return nil
}

// stderrKept is how much of git's stderr an error carries: the end of it, where git says what went
// wrong, and little enough that the error, its prefix and the marker below with it, stays under
// 64 KiB.
//
// The whole of it used to go into the error. A clone or an LFS fetch can print megabytes of
// progress and warnings, and the error goes into the manifest, the log and whatever reads them: one
// noisy repository made a manifest no reader would take and a log line nothing could store.
const stderrKept = 64<<10 - 512

// stderrTail keeps the last max bytes written to it, and counts what it let go of.
type stderrTail struct {
	max     int
	buf     []byte
	dropped int64
}

func (t *stderrTail) Write(p []byte) (int, error) {
	n := len(p)
	if n >= t.max {
		t.dropped += int64(len(t.buf) + n - t.max)
		t.buf = append(t.buf[:0], p[n-t.max:]...)
		return n, nil
	}
	if over := len(t.buf) + n - t.max; over > 0 {
		t.dropped += int64(over)
		t.buf = t.buf[:copy(t.buf, t.buf[over:])]
	}
	t.buf = append(t.buf, p...)
	return n, nil
}

// String is what was kept, and when anything was let go of, a marker at the end saying how much.
func (t *stderrTail) String() string {
	s := strings.TrimSpace(string(t.buf))
	if t.dropped > 0 {
		s += fmt.Sprintf(" [git stderr cut: the first %d bytes dropped, the last %d kept]", t.dropped, len(t.buf))
	}
	return s
}

// command builds every git process gitdr starts. It is the only place one is built, so every
// command gets the same environment: commandEnv's, with the low-speed limits in it.
func (g *Git) command(ctx context.Context, workdir string, cfg []gitConfig, extra, args []string) *exec.Cmd {
	// audited: g.bin is the constant "git" and args are an argv array (no shell), so
	// shell injection is impossible; "-"-leading positional args are guarded with "--".
	// nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command
	cmd := exec.CommandContext(ctx, g.bin, args...)
	if workdir != "" {
		cmd.Dir = workdir
	}
	cmd.Env = commandEnv(cfg, extra)
	// Cancelling ctx kills git, and git is not always the last holder of its stderr: a git-lfs or
	// a remote helper it started can outlive it with the pipe still open, and Wait used to wait
	// for that child however long it ran. A stopped run then never got as far as its manifest.
	// Wait now gives such a child waitDelay to let go, and then closes the pipes itself.
	cmd.WaitDelay = waitDelay
	if g.maxFile > 0 {
		limitFile(cmd, g.maxFile)
	}
	return cmd
}

// waitDelay is how long a killed git's children may hold its output open.
const waitDelay = 5 * time.Second

// A transfer that moves fewer than lowSpeedLimit bytes a second for lowSpeedTime seconds is
// aborted by git, as http.lowSpeedLimit and http.lowSpeedTime. Without them a server that stops
// sending and keeps the connection open holds a clone, a fetch or an ls-remote, and with it the
// run, for good. The clone retry then runs, and a transfer that stalls every time fails its
// repository.
//
// Constants, with no setting of their own: git's GIT_HTTP_LOW_SPEED_LIMIT and
// GIT_HTTP_LOW_SPEED_TIME, which baseEnv passes through, override both, because git reads the
// environment after its configuration. Commands that touch no network ignore them, and git-lfs
// does too; it has its own inactivity timeout, lfs.activitytimeout, 30 seconds by default.
const (
	lowSpeedLimit = "1000" // bytes per second
	lowSpeedTime  = "600"  // seconds
)

// memoryBounds hold git's memory to what a container has, where git's defaults suit a
// workstation.
//
// git maps a pack a gibibyte at a time, with no limit short of 32 TiB, so a pack it reads end to
// end stays resident. Bundling a 6 GiB pack, pack-objects held 3.7 GiB of it in a container
// limited to 4 GiB. core.packedGitWindowSize and core.packedGitLimit, set to git's own values on
// 32-bit machines, bring that down to 256 MiB of pack.
//
// git also runs a thread for every CPU it sees, and in a pod without a CPU limit it sees the
// node's. index-pack, under every clone and restore, resolves deltas on half of them, up to 20,
// each holding whole blobs and 96 MiB of cached bases: a clone of eight 48 MiB files stored as
// deltas took 1 GiB on 14 CPUs. pack-objects searches for deltas on all of them, each thread
// holding a window of blobs with nothing to limit its memory. pack.threads makes them two, which
// took that clone to 297 MiB, pack.windowMemory limits each window, and pack.deltaCacheSize
// halves the deltas pack-objects keeps for writing. Over core.bigFileThreshold a blob gets no
// delta search, and index-pack streams it instead of reading it whole.
//
// None of this changes the objects, refs or deltas git fetches and bundles. The pairs outrank
// every git configuration file, so an operator's ~/.gitconfig cannot raise them.
var memoryBounds = []gitConfig{
	{key: "pack.threads", value: "2"},
	{key: "pack.windowMemory", value: "256m"},
	{key: "pack.deltaCacheSize", value: "128m"},
	{key: "core.bigFileThreshold", value: "64m"},
	{key: "core.packedGitWindowSize", value: "32m"},
	{key: "core.packedGitLimit", value: "256m"},
}

// commandEnv is the environment of every git command: what baseEnv lets through from the
// caller's, then extra, then gitdr's own configuration as GIT_CONFIG_* pairs, the low-speed
// limits first, the memory bounds next and then cfg. The auth header is one of cfg's entries,
// and it travels in GIT_CONFIG_VALUE_n rather than on the command line, where `ps` would show it
// to every other process on the machine.
func commandEnv(cfg []gitConfig, extra []string) []string {
	all := append([]gitConfig{
		{key: "http.lowSpeedLimit", value: lowSpeedLimit},
		{key: "http.lowSpeedTime", value: lowSpeedTime},
	}, memoryBounds...)
	all = append(all, cfg...)
	env := append(baseEnv(), extra...)
	env = append(env, fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(all)))
	for i, c := range all {
		env = append(env,
			fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, c.key),
			fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, c.value),
		)
	}
	return env
}

// extraHeaderKey scopes the auth header to the clone host, so the token is never sent
// to another host (e.g. on redirect). Non-URL remotes fall back to a global key.
func extraHeaderKey(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Scheme != "" && u.Host != "" {
		return fmt.Sprintf("http.%s://%s/.extraHeader", u.Scheme, u.Host)
	}
	return "http.extraHeader"
}

// baseEnv is the part of gitdr's own environment that git and git-lfs are started with: the
// variables passedThrough names, and nothing else.
func baseEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); passedThrough[name] {
			out = append(out, kv)
		}
	}
	return out
}

// passedThrough names every variable of gitdr's environment that git and git-lfs receive, and
// why they need it.
//
// git and git-lfs parse whatever the source sends, so a flaw in either is reached through a
// repository's content. The rest of gitdr's environment is where a run keeps its secrets: the
// destination's AWS_*, GOOGLE_* and AZURE_* credentials, GITDR_MANIFEST_SIGNING_KEY,
// GITDR_ENCRYPTION_KEY, the GitHub App key. git needs none of them, and this list keeps them out
// of git's own environment. That is all it guarantees. What keeps git out of gitdr's environment
// is that gitdr is not dumpable (cmd/gitdr), and nothing here closes what gitdr's user can read
// anyway: a key given as a file, a cloud credentials file, the identity endpoints of the machine
// or the pod. The only credential gitdr hands git is the source's, as the scoped header in
// commandEnv, because fetching is its job.
//
// Named one by one, never by prefix, so a variable gitdr's environment gains later stays out
// until somebody adds it here with its reason. Left out on purpose: the locale, so that git's
// messages, which end up in errors and in the manifest, read the same on every machine;
// GIT_SSL_NO_VERIFY, which turns TLS verification off; and every other GIT_* variable, such as
// GIT_DIR, GIT_ASKPASS or GIT_CONFIG_GLOBAL, which would point git at another repository,
// program or configuration than the one gitdr runs it with.
var passedThrough = map[string]bool{
	// Where git finds git-remote-https and git-lfs, and git-lfs finds git.
	"PATH": true,
	// Where git finds ~/.gitconfig, the operator's own git configuration.
	"HOME": true,
	// Where git and git-lfs write temporary files.
	"TMPDIR": true,
	// A proxy to the source, in each spelling the two read: libcurl, under git, reads
	// http_proxy only in lower case and the rest in either; git-lfs reads every one but
	// ALL_PROXY, in either case.
	"HTTPS_PROXY": true, "https_proxy": true,
	"HTTP_PROXY": true, "http_proxy": true,
	"ALL_PROXY": true, "all_proxy": true,
	"NO_PROXY": true, "no_proxy": true,
	// The CA certificates a source behind a private CA is trusted by: git's own variables,
	// which git-lfs reads as well, and the ones OpenSSL and Go read.
	"GIT_SSL_CAINFO": true, "GIT_SSL_CAPATH": true,
	"SSL_CERT_FILE": true, "SSL_CERT_DIR": true,
	// The operator's override of the low-speed limits above (SPEC §6).
	"GIT_HTTP_LOW_SPEED_LIMIT": true, "GIT_HTTP_LOW_SPEED_TIME": true,
}

// Withheld names the variables in gitdr's environment that would change what git does and that
// git does not get: every GIT_* variable passedThrough leaves out, XDG_CONFIG_HOME and
// SSH_ASKPASS, which git reads, and LD_PRELOAD and LD_LIBRARY_PATH, which change how it runs. Up
// to v0.1.20 git got all of them, so a run that relied on one now behaves differently, and this
// is how it gets to say so. Names only, sorted: a value can carry a credential, as
// GIT_CONFIG_PARAMETERS's can.
//
// Not the locale. Nearly every environment sets one, and all it changes is the language of git's
// messages. Nor the variables gitdr sets on git itself (commandEnv), whose own values git gets
// whatever the environment says, as it did before: the image sets GIT_TERMINAL_PROMPT=0, and a
// warning about it on every run would teach operators to ignore the warning.
func Withheld() []string {
	var names []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if passedThrough[name] || setByGitdr(name) {
			continue
		}
		switch {
		case strings.HasPrefix(name, "GIT_"),
			name == "XDG_CONFIG_HOME", name == "SSH_ASKPASS",
			name == "LD_PRELOAD", name == "LD_LIBRARY_PATH":
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// setByGitdr reports whether gitdr sets the variable name on git itself, in commandEnv.
func setByGitdr(name string) bool {
	switch {
	case name == "GIT_TERMINAL_PROMPT", name == "GIT_LFS_SKIP_SMUDGE", name == "GIT_CONFIG_COUNT",
		strings.HasPrefix(name, "GIT_CONFIG_KEY_"), strings.HasPrefix(name, "GIT_CONFIG_VALUE_"):
		return true
	}
	return false
}
