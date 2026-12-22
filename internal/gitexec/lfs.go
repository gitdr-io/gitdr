package gitexec

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// LFSObject is a git-lfs object as a pointer names it.
type LFSObject struct {
	OID  string // the SHA-256 of its content, 64 lower-case hexadecimal digits
	Size int64
}

// LFSAvailable reports whether the git-lfs binary is installed.
func LFSAvailable() bool {
	_, err := exec.LookPath("git-lfs")
	return err == nil
}

// LFSObjects lists the LFS objects that the refs of repoDir, and everything in their history, point
// at: each id once, with the size its first pointer gives, in the order git-lfs finds them.
//
// The list is git-lfs's own, from the scan `git lfs fetch --all` works from, so the two cannot
// differ on what a pointer is. What a file holds is up to whoever can push, and a reading of our own
// would fail a repository, or pass one, over a file the two read differently. As JSON, because a
// file's name can hold anything and the plain list prints it as it is. That form came with git-lfs
// 3.2.0, in May 2022.
//
// Older ones are still what some systems install, and a repository with no LFS file needs nothing of
// any. So such a one is asked for the plain list, and all that is read of it is that it is empty.
func (g *Git) LFSObjects(ctx context.Context, repoDir string) ([]LFSObject, error) {
	objs, err := g.listLFSObjects(ctx, repoDir)
	if err == nil || !strings.Contains(err.Error(), "unknown flag: --json") {
		return objs, err
	}
	var printed int64
	plain := g.stream(ctx, repoDir, nil, func(out io.Reader) (err error) {
		printed, err = io.Copy(io.Discard, out)
		return err
	}, "lfs", "ls-files", "--all")
	if plain == nil && printed == 0 {
		return nil, nil
	}
	return nil, err
}

func (g *Git) listLFSObjects(ctx context.Context, repoDir string) ([]LFSObject, error) {
	var objs []LFSObject
	err := g.stream(ctx, repoDir, nil, func(out io.Reader) (err error) {
		objs, err = decodeLFSObjects(out)
		return err
	}, "lfs", "ls-files", "--all", "--json")
	return objs, err
}

// CheckLFS reports whether the installed git-lfs can list the objects of a repository that has some,
// as a backup asks it to (LFSObjects). It asks an empty repository.
func (g *Git) CheckLFS(ctx context.Context) error {
	dir, cleanup, err := g.scratchRepo(ctx)
	if err != nil {
		return err
	}
	defer cleanup()
	_, err = g.listLFSObjects(ctx, dir)
	return err
}

// decodeLFSObjects reads `git lfs ls-files --json`: {"files": [{"oid", "size", ...}]}, or a null for
// a repository with no pointers. One file at a time, since a repository can have a great many. It
// reads to the end, where a command that failed has its error (stream).
func decodeLFSObjects(r io.Reader) ([]LFSObject, error) {
	dec := json.NewDecoder(r)
	want := func(d json.Delim) error {
		tok, err := dec.Token()
		if err == nil && tok != d {
			err = fmt.Errorf("the list of LFS files has %v where %q belongs", tok, d)
		}
		return err
	}
	if err := want('{'); err != nil {
		return nil, err
	}
	var objs []LFSObject
	seen := map[string]bool{}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if key != "files" {
			var other json.RawMessage
			if err := dec.Decode(&other); err != nil {
				return nil, err
			}
			continue
		}
		tok, err := dec.Token()
		switch {
		case err != nil:
			return nil, err
		case tok == nil:
			continue
		case tok != json.Delim('['):
			return nil, fmt.Errorf("the list of LFS files is %v", tok)
		}
		for dec.More() {
			var o LFSObject // matched without regard to case
			if err := dec.Decode(&o); err != nil {
				return nil, err
			}
			if !isLFSOID(o.OID) {
				return nil, fmt.Errorf("the list of LFS files has an object id that is not a SHA-256: %q", o.OID)
			}
			if !seen[o.OID] {
				seen[o.OID] = true
				objs = append(objs, o)
			}
		}
		if err := want(']'); err != nil {
			return nil, err
		}
	}
	if err := want('}'); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("the list of LFS files goes on after its end")
		}
		return nil, err
	}
	return objs, nil
}

// isLFSOID reports whether s is an id as git-lfs accepts one. It is checked wherever one becomes
// part of a path.
func isLFSOID(s string) bool {
	return len(s) == 64 && strings.Trim(s, "0123456789abcdef") == ""
}

// LFSFetchAll downloads every LFS object referenced by any ref into repoDir, reusing the clone's
// host-scoped auth. When git-lfs came to its end without some of them the error is an
// *LFSFetchError, and when it was stopped at opts.MaxLFSBytes a *TooLargeError.
func (g *Git) LFSFetchAll(ctx context.Context, repoDir, repoURL string, opts Options) error {
	return g.lfsFetch(ctx, repoDir, lfsAuth(repoURL, opts), opts.MaxLFSBytes)
}

func lfsAuth(repoURL string, opts Options) []gitConfig {
	if opts.AuthHeader == "" {
		return nil
	}
	return []gitConfig{{key: extraHeaderKey(repoURL), value: opts.AuthHeader}}
}

// LFSFetchError is a `git lfs fetch` that came to its end without every object.
type LFSFetchError struct {
	// Server is the LFS server it asked, without any credential its address holds. A repository can
	// name one other than its source's, in its .lfsconfig.
	Server  string
	missing map[string]bool
	err     error
}

func (e *LFSFetchError) Error() string { return e.err.Error() }
func (e *LFSFetchError) Unwrap() error { return e.err }

// SaidMissing reports whether the server answered for every one of objs that it does not have it: a
// 404, "the object does not exist on the server", or a 410, "the object was removed by the owner",
// for that object and in the answer to the batch. A 404 for the whole batch or for a download is not
// that, and neither is any other code.
func (e *LFSFetchError) SaidMissing(objs []LFSObject) bool {
	for _, o := range objs {
		if !e.missing[o.OID] {
			return false
		}
	}
	return len(objs) > 0
}

// lfsFetch runs `git lfs fetch --all` in repoDir.
//
// git-lfs exits 2 whatever went wrong, so what went wrong is read from what it prints. An object the
// server answered an error for is a line of its own,
//
//	[<id>] <message>: [<code>] <message>
//
// and the last line is
//
//	error: failed to fetch some objects from '<server>'
//
// Both read the same from git-lfs 3.3.0 to 3.8.1, the locale is not passed on (commandEnv), and a
// version that worded them otherwise would leave every object unexplained, which fails the
// repository.
func (g *Git) lfsFetch(ctx context.Context, repoDir string, cfg []gitConfig, most int64) error {
	args := []string{"lfs", "fetch", "--all"}
	cmd := g.command(ctx, repoDir, cfg, []string{"GIT_TERMINAL_PROMPT=0", "GIT_LFS_SKIP_SMUDGE=1"}, args)
	said, stderr := &lfsSaid{missing: map[string]bool{}}, &stderrTail{max: stderrKept}
	cmd.Stderr = io.MultiWriter(said, stderr)
	g.logger.Debug("git", "args", args, "dir", repoDir)
	err := runWithin(cmd, repoDir, most)
	var stopped *TooLargeError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &stopped):
		return fmt.Errorf("git %s: %w", args[0], err)
	}

	// The last line comes from what was kept and not from text, which ends in a note of its own when
	// some was dropped: a few hundred missing objects are enough for that.
	text, kept := stderr.String(), strings.TrimSpace(string(stderr.buf))
	last := kept[strings.LastIndexByte(kept, '\n')+1:]
	server, ended := strings.CutPrefix(last, "error: failed to fetch some objects from '")
	if ended {
		server, ended = strings.CutSuffix(server, "'")
	}
	if !ended || ctx.Err() != nil {
		return fmt.Errorf("git %s: %w: %s", args[0], err, text)
	}
	// git-lfs prints the address as it was given one, and a .lfsconfig can hold a password.
	shown := withoutCredential(server)
	return &LFSFetchError{
		Server:  shown,
		missing: said.missing,
		err:     fmt.Errorf("git %s: %w: %s", args[0], err, strings.ReplaceAll(text, server, shown)),
	}
}

// runWithin runs cmd, which fetches LFS objects into repoDir, and stops it with a *TooLargeError once
// the objects there take more than most bytes. Zero is no limit.
//
// No limit of the kernel's adds files together, so they are counted, once a second, or as often as
// counting them allows. This is not the first check. A backup holds the sizes in the pointers to the
// limit before it fetches anything. But an object can be larger than its pointer says, and a server
// that goes by the id alone sends all of it.
func runWithin(cmd *exec.Cmd, repoDir string, most int64) error {
	if most <= 0 {
		return cmd.Run()
	}
	// git starts git-lfs, and a git that is killed leaves it running, and writing. In a group of
	// their own both can be stopped.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	if err := cmd.Start(); err != nil {
		return err
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	for wait := lfsCountEvery; ; {
		select {
		case err := <-ended:
			// git-lfs has written since the last count.
			if wrote, cerr := lfsUse(repoDir); cerr != nil {
				return errors.Join(err, cerr)
			} else if wrote > most {
				return &TooLargeError{Wrote: wrote, Most: most}
			}
			return err
		case <-time.After(wait):
		}
		began := time.Now()
		if wrote, err := lfsUse(repoDir); err == nil && wrote > most {
			_ = cmd.Cancel()
			<-ended
			return &TooLargeError{Wrote: wrote, Most: most}
		}
		wait = max(lfsCountEvery, time.Since(began))
	}
}

// lfsCountEvery is how often the objects of a fetch with a limit are counted.
const lfsCountEvery = time.Second

// lfsUse is DiskUse of the LFS objects in repoDir, whole and in part.
func lfsUse(repoDir string) (int64, error) {
	// The whole ones first. One that is completed meanwhile moves to them from the rest, and is then
	// missed until the next count, where the other order could count it twice.
	store := filepath.Join(repoDir, "lfs")
	objects := filepath.Join(store, "objects")
	whole, err := diskUse(objects, "")
	if err != nil {
		return 0, err
	}
	rest, err := diskUse(store, objects)
	return whole + rest, err
}

// withoutCredential is an address as an error may show it: no user, no password and no query.
func withoutCredential(address string) string {
	u, err := url.Parse(address)
	if err != nil {
		return "(an address that cannot be read)"
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String()
}

// lfsSaid reads what `git lfs fetch` prints among its errors, a line at a time, for the objects the
// server said it does not have.
type lfsSaid struct {
	missing map[string]bool
	line    []byte
}

// lfsLineKept is how much of a line is kept. One cut short no longer has the form missingObject
// looks for.
const lfsLineKept = 8 << 10

func (s *lfsSaid) Write(p []byte) (int, error) {
	for part := range bytes.Lines(p) {
		s.line = append(s.line, part[:min(len(part), lfsLineKept-len(s.line))]...)
		if part[len(part)-1] != '\n' {
			break // the line goes on in the next write
		}
		if oid, ok := missingObject(strings.TrimSuffix(string(s.line), "\n")); ok {
			s.missing[oid] = true
		}
		s.line = s.line[:0]
	}
	return len(p), nil
}

// missingObject reads a line of git-lfs's errors that says the server does not have an object.
//
// The whole line has to have the form, with the message the same both times. git-lfs also prints
// "[<file name>] <what went wrong>", for a download whose address ran out before it began, and a
// file can be called "<id>] m: [404] m".
func missingObject(line string) (oid string, ok bool) {
	if len(line) < 67 || line[0] != '[' || line[65:67] != "] " || !isLFSOID(line[1:65]) {
		return "", false
	}
	for _, code := range []string{": [404] ", ": [410] "} {
		if m, again, found := strings.Cut(line[67:], code); found && m == again {
			return line[1:65], true
		}
	}
	return "", false
}

// LFSServer is the LFS server git-lfs asks for the objects of a repository cloned from repoURL, when
// nothing names another.
func LFSServer(repoURL string) string {
	u := strings.TrimSuffix(repoURL, "/")
	if path.Ext(u) != ".git" {
		u += ".git"
	}
	return u + "/info/lfs"
}

// LFSAsk asks the source's own LFS server for these objects and for nothing else. nil means it gave
// every one, and what an *LFSFetchError says of them is the server's word.
//
// git-lfs fetches what the pointers in a repository name and cannot be told an object, so this
// fetches in a repository made for it, whose one commit has a pointer to each object. All that comes
// from the repository being copied is ids and sizes. None of its file names do, which git-lfs prints
// among its errors, and neither does its .lfsconfig, which can name another server.
//
// An object the server does have is downloaded, and thrown away with that repository.
func (g *Git) LFSAsk(ctx context.Context, repoURL string, objs []LFSObject, opts Options) error {
	var commit bytes.Buffer
	commit.WriteString("commit refs/gitdr/lfs\ncommitter gitdr <gitdr> 0 +0000\ndata 0\n")
	for _, o := range objs {
		if !isLFSOID(o.OID) {
			return fmt.Errorf("not an LFS object id: %q", o.OID)
		}
		pointer := fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", o.OID, o.Size)
		fmt.Fprintf(&commit, "M 100644 inline %s\ndata %d\n%s\n", o.OID, len(pointer), pointer)
	}

	dir, cleanup, err := g.scratchRepo(ctx)
	if err != nil {
		return err
	}
	defer cleanup()
	if err := g.pipe(ctx, dir, &commit, nil, "fast-import", "--quiet"); err != nil {
		return fmt.Errorf("scratch repo: %w", err)
	}
	return g.lfsFetch(ctx, dir, append(lfsAuth(repoURL, opts), gitConfig{key: "remote.origin.url", value: repoURL}), opts.MaxLFSBytes)
}

// LFSNamedIn returns the objects of objs that a pointer in the history of these commits names. A
// commit repoDir does not have is passed over, so the answer can leave an object out and never makes
// one up.
func (g *Git) LFSNamedIn(ctx context.Context, repoDir string, commits []string, objs []LFSObject) ([]LFSObject, error) {
	// Every blob small enough to be a pointer, and then the pointer lines in what they hold.
	var blobs bytes.Buffer
	if err := g.pipe(ctx, repoDir, strings.NewReader(strings.Join(commits, "\n")+"\n"), &blobs,
		"rev-list", "--objects", "--no-object-names", "--ignore-missing",
		"--filter=object:type=blob", "--filter=blob:limit=1k", "--stdin"); err != nil {
		return nil, err
	}
	named := make(map[string]bool, len(objs))
	for _, o := range objs {
		named[o.OID] = false
	}
	if err := g.stream(ctx, repoDir, &blobs, func(out io.Reader) error {
		for r := bufio.NewReaderSize(out, 64<<10); ; {
			line, err := r.ReadSlice('\n') // one longer than the buffer comes in pieces
			oid, ok := bytes.CutPrefix(bytes.TrimRight(line, "\r\n"), []byte("oid sha256:"))
			if _, wanted := named[string(oid)]; ok && wanted {
				named[string(oid)] = true
			}
			switch {
			case errors.Is(err, io.EOF):
				return nil
			case err != nil && !errors.Is(err, bufio.ErrBufferFull):
				return err
			}
		}
	}, "cat-file", "--batch"); err != nil {
		return nil, err
	}
	var out []LFSObject
	for _, o := range objs {
		if named[o.OID] {
			out = append(out, o)
		}
	}
	return out, nil
}

// stream runs git and gives read what it prints, as it comes, with git's error in place of the end
// when git failed. It returns once git has ended, with what read returned.
func (g *Git) stream(ctx context.Context, workdir string, stdin io.Reader, read func(io.Reader) error, args ...string) error {
	out, in := io.Pipe()
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		_ = in.CloseWithError(g.pipe(ctx, workdir, stdin, in, args...))
	}()
	err := read(out)
	_ = out.Close() // git stops writing to a reader that gave up
	<-ended
	return err
}

// pipe runs git between stdin and stdout, either of which can be nil. It is for commands that touch
// no network.
func (g *Git) pipe(ctx context.Context, workdir string, stdin io.Reader, stdout io.Writer, args ...string) error {
	cmd := g.command(ctx, workdir, nil, []string{"GIT_TERMINAL_PROMPT=0"}, args)
	stderr := &stderrTail{max: stderrKept}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	g.logger.Debug("git", "args", args, "dir", workdir)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git %s: %w: %s", args[0], err, stderr)
	}
	return nil
}
