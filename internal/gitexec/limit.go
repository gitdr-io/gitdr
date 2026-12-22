package gitexec

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// TooLargeError is a command that was stopped because of how much it wrote.
type TooLargeError struct {
	Wrote int64 // for a single file, the limit itself: the kernel stops it there
	Most  int64 // the limit
}

func (e *TooLargeError) Error() string {
	return fmt.Sprintf("stopped at %d bytes, with %d allowed", e.Wrote, e.Most)
}

// WithMaxFile returns a Git whose commands cannot write a file of more than most bytes. One that
// tries ends in a *TooLargeError. Zero is no limit.
//
// A clone writes one pack and a bundle is one file, so this is the limit on what either can take.
// The kernel holds it (RLIMIT_FSIZE), on git and on every process git starts: a write past the limit
// fails, so the file stops there exactly and nobody has to watch it grow.
//
// Go has no way to start a process with a limit on it. Setting one from outside once git runs would
// leave git the time to start the process that writes the pack without it. So gitdr starts itself
// under another name (init, below), and that process puts the limit on itself and becomes git.
func (g *Git) WithMaxFile(most int64) *Git {
	limited := *g
	limited.maxFile = most
	return &limited
}

// limiterName is the name gitdr starts itself under to become git with a limit on it.
const limiterName = "gitdr-file-limit"

// limitFile makes cmd start as git with a limit on the files it writes.
func limitFile(cmd *exec.Cmd, most int64) {
	if cmd.Err != nil {
		return // there is no git to start
	}
	cmd.Args = append([]string{limiterName, strconv.FormatInt(most, 10), cmd.Path}, cmd.Args...)
	cmd.Path = "/proc/self/exe" // this program, even when its file was replaced since it started
	if runtime.GOOS != "linux" {
		cmd.Path, cmd.Err = os.Executable()
	}
}

// An init and not a call in main, because it has to hold in every program this package is part of. A
// test binary without it would take itself for a new run of its tests, and start again.
func init() {
	if os.Args[0] == limiterName {
		fmt.Fprintln(os.Stderr, "gitdr: start git with a limit on the files it writes:", becomeLimited(os.Args[1:]))
		os.Exit(127)
	}
}

// becomeLimited turns this process into the program at args[1], called with the rest of args, which
// cannot write a file of more than args[0] bytes. It returns only when that failed.
func becomeLimited(args []string) error {
	if len(args) < 3 {
		return errors.New("no command")
	}
	most, err := strconv.ParseUint(args[0], 10, 63)
	if err != nil {
		return err
	}
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
		return err
	}
	limit.Max = min(most, limit.Max) // a lower one that is already there stays
	limit.Cur = limit.Max
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
		return err
	}
	// The kernel also sends SIGXFSZ, which ends the process there and then, and all git says is that
	// one of its programs is gone. With the signal ignored, and a process stays that way when it
	// becomes another, the write returns an error, and git names it.
	signal.Ignore(syscall.SIGXFSZ)
	return syscall.Exec(args[1], args[2:], os.Environ())
}

// hitMaxFile reports whether git said it could not write because of the limit. The words are the C
// library's for EFBIG, in English because the locale is not passed on (passedThrough). git puts
// "remote: " before every line that the source sent.
func hitMaxFile(stderr string) bool {
	for line := range strings.Lines(stderr) {
		if !strings.HasPrefix(line, "remote: ") && strings.HasSuffix(strings.TrimSpace(line), ": File too large") {
			return true
		}
	}
	return false
}

// DiskUse is how much the files under dir take on the disk: the length of each, or the blocks it
// occupies when that is more, which for a great many small ones it is.
func DiskUse(dir string) (int64, error) { return diskUse(dir, "") }

// diskUse is DiskUse without what is under except.
func diskUse(dir, except string) (int64, error) {
	var total int64
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && path == except {
			return fs.SkipDir
		}
		var info fs.FileInfo
		if err == nil {
			info, err = d.Info()
		}
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil // gone since its folder was read, or never there
		case err != nil:
			return err
		}
		size := info.Size()
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			size = max(size, st.Blocks*512)
		}
		total += size
		return nil
	})
	return total, err
}
