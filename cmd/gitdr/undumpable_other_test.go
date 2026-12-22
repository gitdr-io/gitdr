//go:build !linux

package main

import (
	"runtime"
	"testing"
)

// The Linux tests are in undumpable_linux_test.go.
func TestGitCannotReadTheEngine(t *testing.T) {
	t.Skip("PR_SET_DUMPABLE is Linux-only and gitdr ships for Linux only; on " + runtime.GOOS + " undumpable does nothing")
}

func TestAnEngineOnlyRootCanReadStillLimitsGit(t *testing.T) {
	t.Skip("needs root on Linux, where gitdr runs; internal/gitexec has the limit's own tests, which run on " + runtime.GOOS + " too")
}

func TestTheKernelClosesTheStartupWindow(t *testing.T) {
	t.Skip("the dumpable flag and /proc are Linux-only, and gitdr ships for Linux only; nothing to check on " + runtime.GOOS)
}
