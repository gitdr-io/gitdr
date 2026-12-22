//go:build linux

package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"gitdr.io/gitdr/internal/gitexec"
)

// cloneWithALimit takes the engine's user and clones the repository at os.Args[1] into os.Args[2]
// with a limit smaller than its pack, and prints how that ended.
func cloneWithALimit() int {
	if err := becomeEngineUser(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	err := gitexec.New(nil).WithMaxFile(64<<10).CloneMirror(context.Background(), "file://"+os.Args[1], os.Args[2], gitexec.Options{})
	var stopped *gitexec.TooLargeError
	if errors.As(err, &stopped) {
		fmt.Print("stopped at the limit")
		return 0
	}
	fmt.Printf("not stopped at the limit: %v", err)
	return 0
}

// The image installs gitdr so that the user it runs as can start it and cannot read it, and a limit
// on git is put there by gitdr starting itself. This is that start, from a binary owned by root with
// mode 0711.
func TestAnEngineOnlyRootCanReadStillLimitsGit(t *testing.T) {
	needsRoot(t, "this test gives the engine to root and runs it as another user")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "gitdr-limiter-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	src, out := filepath.Join(dir, "src"), filepath.Join(dir, "out")
	big := make([]byte, 1<<20)
	if _, err := rand.Read(big); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	engine := filepath.Join(dir, "limiter")
	for _, err := range []error{
		os.Chmod(dir, 0o755), os.Mkdir(src, 0o755), os.Mkdir(out, 0o755), os.Chown(out, engineUser, engineUser),
		os.WriteFile(filepath.Join(src, "big"), big, 0o644),
		// The repository is root's, and git serves only its own user's unless it is told otherwise.
		os.WriteFile(filepath.Join(dir, ".gitconfig"), []byte("[safe]\n\tdirectory = *\n"), 0o644),
		os.WriteFile(engine, b, 0o755), os.Chmod(engine, 0o711),
	} {
		if err != nil {
			t.Fatal(err)
		}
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

	cmd := exec.Command(engine, src, filepath.Join(out, "m.git"))
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir}
	if got, err := cmd.CombinedOutput(); err != nil || string(got) != "stopped at the limit" {
		t.Errorf("the clone: %v, %s", err, got)
	}
}
