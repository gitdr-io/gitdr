package gitexec

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// scriptGit is a Git whose git is this shell script.
func scriptGit(t *testing.T, script string) *Git {
	t.Helper()
	g := New(nil)
	g.bin = filepath.Join(t.TempDir(), "git")
	if err := os.WriteFile(g.bin, []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return g
}

// The limit is the kernel's. It holds in the program that writes, which is one git starts, and the
// file stops at the limit exactly.
func TestAFileStopsAtTheLimit(t *testing.T) {
	const limit = 100_000
	g := scriptGit(t, `sh -c 'head -c 5000000 /dev/zero > "$1"' - "$5"`)
	for _, tc := range []struct {
		name string
		g    *Git
		want int64
	}{
		{"with a limit", g.WithMaxFile(limit), limit},
		{"without one", g, 5_000_000},
		{"with none", g.WithMaxFile(0), 5_000_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pack := filepath.Join(t.TempDir(), "pack")
			err := tc.g.CloneMirror(context.Background(), pack, "unused", Options{})
			if info, serr := os.Stat(pack); serr != nil || info.Size() != tc.want {
				t.Errorf("the file is %v (%v), want %d bytes; git: %v", info, serr, tc.want, err)
			}
		})
	}
}

// A clone and a bundle over the limit say so, with git's own programs writing, and one under it is
// what it always was.
func TestAGitOverTheLimitSaysSo(t *testing.T) {
	src := t.TempDir()
	big := make([]byte, 1<<20)
	if _, err := rand.Read(big); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "big"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-q"}, {"add", "."},
		{"-c", "user.name=t", "-c", "user.email=t@example.test", "commit", "-q", "-m", "x"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = src
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}

	ctx, g := context.Background(), New(nil)
	mirror := filepath.Join(t.TempDir(), "m.git")
	bundle := filepath.Join(t.TempDir(), "m.bundle")
	const roomy, tight = 4 << 20, 1 << 19
	if err := g.WithMaxFile(roomy).CloneMirror(ctx, "file://"+src, mirror, Options{}); err != nil {
		t.Fatalf("a clone under the limit: %v", err)
	}
	if err := g.WithMaxFile(roomy).BundleAll(ctx, mirror, bundle); err != nil {
		t.Fatalf("a bundle under the limit: %v", err)
	}
	for name, err := range map[string]error{
		"clone":  g.WithMaxFile(tight).CloneMirror(ctx, "file://"+src, filepath.Join(t.TempDir(), "m.git"), Options{}),
		"bundle": g.WithMaxFile(tight).BundleAll(ctx, mirror, filepath.Join(t.TempDir(), "m.bundle")),
	} {
		var stopped *TooLargeError
		if !errors.As(err, &stopped) || stopped.Wrote != tight || stopped.Most != tight {
			t.Errorf("a %s over the limit = %v, want a *TooLargeError at %d", name, err, tight)
		}
	}
}

// Only git's own words say that the limit was hit. The source can send any line it likes, and git
// marks those.
func TestHitMaxFile(t *testing.T) {
	for stderr, want := range map[string]bool{
		"fatal: write error: File too large\nfatal: fetch-pack: invalid index-pack output":  true,
		"fatal: sha1 file '<stdout>' write error: File too large\nerror: pack-objects died": true,
		"warning: x\r\nfatal: write error: File too large\r\n":                              true,
		"remote: fatal: write error: File too large\nfatal: early EOF":                      false,
		"fatal: write error: No space left on device":                                       false,
		"fatal: File too large to be cloned, says nobody":                                   false,
		"": false,
	} {
		if got := hitMaxFile(stderr); got != want {
			t.Errorf("hitMaxFile(%q) = %v, want %v", stderr, got, want)
		}
	}
}

// The process that becomes git keeps a lower limit that it was started with, and says what is wrong
// when it cannot become git.
func TestBecomeLimited(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	start := func(args ...string) (string, error) {
		cmd := &exec.Cmd{Path: exe, Args: append([]string{limiterName}, args...), Dir: t.TempDir()}
		out, err := cmd.CombinedOutput()
		if info, serr := os.Stat(filepath.Join(cmd.Dir, "f")); serr == nil {
			return fmt.Sprint(info.Size()), nil
		}
		return string(out), err
	}
	const write = "head -c 50000 /dev/zero > f"
	if got, err := start("20000", exe, limiterName, "30000", "/bin/sh", "sh", "-c", write); err != nil || got != "20000" {
		t.Errorf("a limit of 30000 under one of 20000 let %s bytes be written (%v), want 20000", got, err)
	}
	for _, args := range [][]string{nil, {"20000", "/bin/sh"}, {"-1", "/bin/sh", "sh", "-c", write}, {"20000", "/nowhere/git", "git"}} {
		got, err := start(args...)
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 127 || !strings.HasPrefix(got, "gitdr: start git with a limit") || strings.Contains(got, "goroutine") {
			t.Errorf("started with %q: %v, %q, want exit status 127 and the reason", args, err, got)
		}
	}

	// A git that is not there is the error it always was.
	g := New(nil)
	g.bin = "no-such-git"
	if err := g.WithMaxFile(1).CloneMirror(context.Background(), "x", "y", Options{}); !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("no git: %v, want exec.ErrNotFound", err)
	}
}

// What an LFS fetch leaves is counted when it ends too, whatever it said: one that is over between
// two counts is still over. The question about missing objects has the same limit, on a repository
// of its own.
func TestAnLFSFetchIsCountedWhenItEnds(t *testing.T) {
	g := scriptGit(t, `[ "$1" = lfs ] && mkdir -p lfs/objects/aa/bb && head -c 60000 /dev/zero > lfs/objects/aa/bb/x
exit 0`)
	ctx := context.Background()
	ask := []LFSObject{{OID: strings.Repeat("ab", 32), Size: 1}}
	for most, over := range map[int64]bool{0: false, 50_000: true, 200_000: false} {
		opts := Options{MaxLFSBytes: most}
		for name, err := range map[string]error{
			"LFSFetchAll": g.LFSFetchAll(ctx, t.TempDir(), fakeRemote, opts),
			"LFSAsk":      g.LFSAsk(ctx, fakeRemote, ask, opts),
		} {
			var stopped *TooLargeError
			if errors.As(err, &stopped) != over || (err != nil) != over {
				t.Errorf("%s with at most %d bytes = %v, want over the limit: %v", name, most, err, over)
			}
		}
	}
}

// A fetch that goes on is stopped, and so is what it started: git-lfs is git's child, and outlives a
// git that is killed alone.
func TestAnLFSFetchOverTheLimitIsStoppedWhole(t *testing.T) {
	// 20 MB over some 10 seconds, and then it ends by itself: a fetch nobody stops must not fill a disk.
	g := scriptGit(t, `mkdir -p lfs/incomplete
sh -c 'for i in $(seq 200); do head -c 100000 /dev/zero; sleep 0.05; done > lfs/incomplete/x'
echo unreachable`)
	repo := t.TempDir()
	start := time.Now()
	err := g.LFSFetchAll(context.Background(), repo, fakeRemote, Options{MaxLFSBytes: 500_000})
	var stopped *TooLargeError
	if !errors.As(err, &stopped) || stopped.Wrote <= 500_000 || stopped.Most != 500_000 {
		t.Fatalf("after %s: %v, want a *TooLargeError over 500000 bytes", time.Since(start), err)
	}
	size := func() int64 {
		info, err := os.Stat(filepath.Join(repo, "lfs", "incomplete", "x"))
		if err != nil {
			t.Fatal(err)
		}
		return info.Size()
	}
	before := size()
	time.Sleep(300 * time.Millisecond)
	if after := size(); after != before {
		t.Errorf("the file went on growing after the fetch was stopped, from %d to %d", before, after)
	}
}

func TestDiskUse(t *testing.T) {
	dir := t.TempDir()
	for i := range 100 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprint(i)), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	small, err := DiskUse(dir)
	if err != nil || small < 100*512 {
		t.Fatalf("DiskUse = %d, %v, want a block or more for each of 100 files of a byte", small, err)
	}
	big := filepath.Join(dir, "more", "big")
	if err := os.MkdirAll(filepath.Dir(big), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(big, make([]byte, 1<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	all, err := DiskUse(dir)
	if err != nil || all < small+1<<20 {
		t.Errorf("DiskUse = %d, %v, want at least a MiB more than %d", all, err, small)
	}
	if n, err := diskUse(dir, filepath.Dir(big)); err != nil || n >= 1<<20 {
		t.Errorf("without the folder: %d, %v, want what the small files take", n, err)
	}
	if n, err := DiskUse(filepath.Join(dir, "nowhere")); err != nil || n != 0 {
		t.Errorf("a folder that is not there: %d, %v, want 0", n, err)
	}
}
