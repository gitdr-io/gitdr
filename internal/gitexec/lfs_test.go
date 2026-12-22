package gitexec

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// One id, and what a server says of it.
var (
	idA = strings.Repeat("a1", 32)
	idB = strings.Repeat("b2", 32)
)

// A line says an object is missing only when all of it has the form git-lfs prints for a server's
// 404 or 410 about that object.
func TestMissingObjectReadsTheWholeLine(t *testing.T) {
	for _, tc := range []struct {
		name, line string
		want       bool
	}{
		{"404", "[" + idA + "] Object does not exist on the server: [404] Object does not exist on the server", true},
		{"410", "[" + idA + "] removed by the owner: [410] removed by the owner", true},
		{"no message", "[" + idA + "] : [404] ", true},
		{"a message with a colon in it", "[" + idA + "] a: b: [404] a: b", true},
		{"403", "[" + idA + "] no: [403] no", false},
		{"422", "[" + idA + "] Object " + idA + " is not 7 bytes: [422] Object " + idA + " is not 7 bytes", false},
		{"500", "[" + idA + "] no: [500] no", false},
		{"4040", "[" + idA + "] no: [4040] no", false},
		{"another message the second time", "[" + idA + "] no: [404] yes", false},
		{"more after it", "[" + idA + "] no: [404] no, but", false},
		{"something before it", " [" + idA + "] no: [404] no", false},
		{"an id one digit short", "[" + idA[1:] + "] no: [404] no", false},
		{"an id in capitals", "[" + strings.ToUpper(idA) + "] no: [404] no", false},
		{"no code", "[" + idA + "] no", false},
		{"empty", "", false},
		// Printed by git-lfs 3.8.1 for a download whose address had run out, of a file that was
		// called "<id>] m: [404] m".
		{"a file name made to look like it", "[" + idA + `] m: [404] m] LFS: action "download" expires at 01 Jan 01 02:00 EET`, false},
	} {
		oid, ok := missingObject(tc.line)
		if ok != tc.want || (ok && oid != idA) {
			t.Errorf("%s: missingObject(%q) = %q, %v; want %v", tc.name, tc.line, oid, ok, tc.want)
		}
	}
}

// What git-lfs prints arrives in pieces that end anywhere, and a line can be longer than is kept.
func TestLFSSaidPutsLinesTogether(t *testing.T) {
	line := func(id, m string) string { return "[" + id + "] " + m + ": [404] " + m + "\n" }
	long := strings.Repeat("x", lfsLineKept)
	text := "Fetching all references...\n" + line(idA, "gone") + line(idB, long) + line(strings.Repeat("c3", 32), "gone") + "error: the end"
	for _, size := range []int{1, 7, 64, 4096, len(text)} {
		s := &lfsSaid{missing: map[string]bool{}}
		for part := range slices.Chunk([]byte(text), size) {
			if n, err := s.Write(part); n != len(part) || err != nil {
				t.Fatalf("Write = %d, %v", n, err)
			}
			if len(s.line) > lfsLineKept {
				t.Fatalf("%d bytes of a line kept, more than %d", len(s.line), lfsLineKept)
			}
		}
		// The long line was cut, so it has not the form, and the one after it is read all the same.
		if len(s.missing) != 2 || !s.missing[idA] || !s.missing[strings.Repeat("c3", 32)] {
			t.Errorf("in pieces of %d: missing = %v", size, s.missing)
		}
	}
}

func TestSaidMissingIsAboutEveryObject(t *testing.T) {
	e := &LFSFetchError{missing: map[string]bool{idA: true}}
	a, b := LFSObject{OID: idA}, LFSObject{OID: idB}
	for _, tc := range []struct {
		objs []LFSObject
		want bool
	}{
		{[]LFSObject{a}, true},
		{[]LFSObject{a, b}, false},
		{[]LFSObject{b}, false},
		{nil, false}, // nothing was asked about, so nothing was said
	} {
		if got := e.SaidMissing(tc.objs); got != tc.want {
			t.Errorf("SaidMissing(%v) = %v, want %v", tc.objs, got, tc.want)
		}
	}
}

func TestDecodeLFSObjects(t *testing.T) {
	file := func(oid string, size int64) string {
		return fmt.Sprintf(`{"name":"x\"]}","size":%d,"checkout":false,"downloaded":false,"oid_type":"sha256","oid":%q,"version":"v"}`, size, oid)
	}
	for _, tc := range []struct {
		name, json string
		want       []LFSObject
		wantErr    string
	}{
		{"none", `{"files": null}`, nil, ""},
		{"an empty list", `{"files": []}`, nil, ""},
		{"two", `{"files": [` + file(idB, 2) + `,` + file(idA, 1) + `]}`, []LFSObject{{idB, 2}, {idA, 1}}, ""},
		{"an id twice, with the first size", `{"files": [` + file(idA, 1) + `,` + file(idA, 7) + `]}`, []LFSObject{{idA, 1}}, ""},
		{"a field a later version adds", `{"version": {"n": 2}, "files": [` + file(idA, 1) + `], "more": [1]}`, []LFSObject{{idA, 1}}, ""},
		{"an id that is a path", `{"files": [` + file("../../../../etc/passwd", 1) + `]}`, nil, "not a SHA-256"},
		{"an id of another length", `{"files": [` + file(idA[:40], 1) + `]}`, nil, "not a SHA-256"},
		{"cut short", `{"files": [` + file(idA, 1), nil, "EOF"},
		{"nothing at all", ``, nil, "EOF"},
		{"not a list", `{"files": {}}`, nil, "the list of LFS files is {"},
		{"a list on its own", `[]`, nil, `has [ where "{" belongs`},
		{"text after it", `{"files": null} panic`, nil, "invalid character"},
		{"another document after it", `{"files": null}{}`, nil, "goes on after its end"},
	} {
		got, err := decodeLFSObjects(strings.NewReader(tc.json))
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || got != nil {
				t.Errorf("%s: %v, %v; want an error saying %q", tc.name, got, err, tc.wantErr)
			}
			continue
		}
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, %v; want %v", tc.name, got, err, tc.want)
		}
	}
}

func TestLFSServer(t *testing.T) {
	for url, want := range map[string]string{
		"https://github.com/acme/api.git":            "https://github.com/acme/api.git/info/lfs",
		"https://gitlab.com/acme/platform/api":       "https://gitlab.com/acme/platform/api.git/info/lfs",
		"https://git.example.test:8443/acme/api/":    "https://git.example.test:8443/acme/api.git/info/lfs",
		"https://github.com/acme/site.github.io":     "https://github.com/acme/site.github.io.git/info/lfs",
		"https://github.com/acme/site.github.io.git": "https://github.com/acme/site.github.io.git/info/lfs",
	} {
		if got := LFSServer(url); got != want {
			t.Errorf("LFSServer(%q) = %q, want %q", url, got, want)
		}
	}
}

func TestWithoutCredential(t *testing.T) {
	for address, want := range map[string]string{
		"https://lfs.example.test/acme":                    "https://lfs.example.test/acme",
		"https://ann:hunter2@lfs.example.test:8443/a b":    "https://lfs.example.test:8443/a%20b",
		"https://ghp_token@lfs.example.test/acme":          "https://lfs.example.test/acme",
		"https://lfs.example.test/acme?token=hunter2#frag": "https://lfs.example.test/acme",
		"https://ann:hunter2@lfs.example.test:port/":       "(an address that cannot be read)",
	} {
		if got := withoutCredential(address); got != want {
			t.Errorf("withoutCredential(%q) = %q, want %q", address, got, want)
		}
	}
}

// lfsGit writes a stand-in for git that answers `git lfs fetch` with text on stderr and exit code 2.
func lfsGit(t *testing.T, text string) *Git {
	t.Helper()
	dir := t.TempDir()
	said, bin := filepath.Join(dir, "said"), filepath.Join(dir, "git")
	if err := os.WriteFile(said, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ncat '"+said+"' >&2\nexit 2\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	g := New(nil)
	g.bin = bin
	return g
}

// Only a fetch that came to its end says anything about an object. One that crashed, or was cut
// off, said what it had said so far.
func TestAnLFSFetchThatDidNotEndSaysNothingAboutObjects(t *testing.T) {
	gone := "[" + idA + "] gone: [404] gone\n"
	const end = "error: failed to fetch some objects from 'https://git.example.test/octo/hello.git/info/lfs'\n"
	for _, tc := range []struct {
		name, said string
		ended      bool
	}{
		{"ended", "Fetching all references...\n" + gone + end, true},
		{"crashed after it", gone + "panic: runtime error\n", false},
		{"cut off in its last line", gone + "error: failed to fetch some objects from 'https://git.exam", false},
		{"went on after its end", gone + end + "one more line\n", false},
		{"nothing", "", false},
	} {
		err := lfsGit(t, tc.said).LFSFetchAll(context.Background(), t.TempDir(), fakeRemote, Options{})
		var ended *LFSFetchError
		if got := errors.As(err, &ended); err == nil || got != tc.ended {
			t.Errorf("%s: %v, an *LFSFetchError: %v, want %v", tc.name, err, got, tc.ended)
			continue
		}
		if tc.ended && (ended.Server != LFSServer(fakeRemote) || !ended.SaidMissing([]LFSObject{{OID: idA}})) {
			t.Errorf("%s: asked %q, missing %v", tc.name, ended.Server, ended.missing)
		}
	}
}

// A few hundred missing objects print more than the end of stderr an error keeps, and each of them
// is read all the same.
func TestMoreMissingObjectsThanTheErrorKeeps(t *testing.T) {
	var said strings.Builder
	var objs []LFSObject
	for i := range 2000 {
		o := LFSObject{OID: fmt.Sprintf("%064x", i), Size: 1}
		objs = append(objs, o)
		fmt.Fprintf(&said, "[%s] Object does not exist on the server: [404] Object does not exist on the server\n", o.OID)
	}
	if said.Len() < 2*stderrKept {
		t.Fatalf("%d bytes do not outgrow the %d kept", said.Len(), stderrKept)
	}
	said.WriteString("error: failed to fetch some objects from 'https://git.example.test/octo/hello.git/info/lfs'\n")
	err := lfsGit(t, said.String()).LFSFetchAll(context.Background(), t.TempDir(), fakeRemote, Options{})
	var ended *LFSFetchError
	if !errors.As(err, &ended) || !ended.SaidMissing(objs) {
		t.Fatalf("not every one of the %d objects was read as missing: %.300v", len(objs), err)
	}
}

// git-lfs prints the server's address as it was given it, and one from a .lfsconfig can hold a
// password somebody committed.
func TestAnLFSErrorHoldsNoPassword(t *testing.T) {
	err := lfsGit(t, "error: failed to fetch some objects from 'https://ann:hunter2@lfs.example.test/acme'\n").
		LFSFetchAll(context.Background(), t.TempDir(), fakeRemote, Options{})
	var ended *LFSFetchError
	if !errors.As(err, &ended) || ended.Server != "https://lfs.example.test/acme" {
		t.Fatalf("%v", err)
	}
	if strings.Contains(err.Error(), "hunter2") || !strings.Contains(err.Error(), "from 'https://lfs.example.test/acme'") {
		t.Errorf("error %q, want the address without its password", err)
	}
}

// The objects a history names, by id, whatever else is in it.
func TestLFSNamedIn(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("HOME", t.TempDir())
	repo := t.TempDir()
	git(t, repo, "init", "-q")
	pointer := func(id string) string {
		return "version https://git-lfs.github.com/spec/v1\noid sha256:" + id + "\nsize 5\n"
	}
	commit := func(name, body string) string {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		git(t, repo, "add", ".")
		git(t, repo, "commit", "-q", "-m", name)
		oid, err := New(nil).HeadOID(context.Background(), repo)
		if err != nil {
			t.Fatal(err)
		}
		return oid
	}
	idC, idD := strings.Repeat("c3", 32), strings.Repeat("d4", 32)
	commit("a.bin", pointer(idA))
	first := commit("a.bin", "no longer a pointer")
	second := commit("b.bin", strings.ReplaceAll(pointer(idB), "\n", "\r\n"))
	commit("large.txt", strings.Repeat("oid sha256:"+idC+"\n", 200)) // too large to be a pointer
	third := commit("line.txt", strings.Repeat("x", 900))

	all := []LFSObject{{idD, 1}, {idC, 1}, {idB, 1}, {idA, 1}}
	gone := strings.Repeat("0123456789", 4) // a commit rewritten away since
	for _, tc := range []struct {
		name    string
		commits []string
		want    []LFSObject
	}{
		{"what an older version of a file named", []string{first}, []LFSObject{{idA, 1}}},
		{"and what a later commit names", []string{second}, []LFSObject{{idB, 1}, {idA, 1}}},
		{"a file too large to be a pointer is none", []string{third}, []LFSObject{{idB, 1}, {idA, 1}}},
		{"a commit that is not there is passed over", []string{gone, first}, []LFSObject{{idA, 1}}},
		{"none of the commits is there", []string{gone}, nil},
		{"no commits", nil, nil},
	} {
		got, err := New(nil).LFSNamedIn(context.Background(), repo, tc.commits, all)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, %v; want %v", tc.name, got, err, tc.want)
		}
	}
}

// A list that does not read ends the command that prints it, and the call with it.
func TestStreamEndsWithItsReader(t *testing.T) {
	g := lfsGit(t, "")
	if err := os.WriteFile(g.bin, []byte("#!/bin/sh\nwhile :; do echo '{\"files\": {'; done\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if objs, err := g.LFSObjects(ctx, t.TempDir()); err == nil || objs != nil || ctx.Err() != nil {
		t.Errorf("%v, %v; want the error of the list, before the 30 seconds are over", objs, err)
	}
}

// A git-lfs too old for the list says so on stderr, and that is the error of a repository that has an
// LFS file. One that has none needs nothing of git-lfs, and passes. Any other failure of the list is
// one, whatever the plain list would say.
func TestAnOldGitLFS(t *testing.T) {
	const old = "Error: unknown flag: --json"
	for _, tc := range []struct{ name, says, plain, wantErr string }{
		{"no LFS file", old, "", ""},
		{"an LFS file", old, "echo 'a1a1a1a1a1 - big.bin'", old},
		{"the plain list fails too", old, "exit 3", old},
		{"it prints and fails", old, "echo x; exit 3", old},
		{"another error", "could not scan", "", "could not scan"},
	} {
		dir := t.TempDir()
		bin := filepath.Join(dir, "git")
		script := "#!/bin/sh\ncase \"$*\" in\n*--json*) echo '" + tc.says + "' >&2; exit 2;;\n*'lfs ls-files --all') " + tc.plain + ";;\n*init*) ;;\n*) exit 9;;\nesac\n"
		if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		g := New(nil)
		g.bin = bin
		objs, err := g.LFSObjects(context.Background(), dir)
		if objs != nil || (err == nil) != (tc.wantErr == "") || (err != nil && !strings.Contains(err.Error(), "exit status 2: "+tc.wantErr)) {
			t.Errorf("%s: %v, %v; want the error %q", tc.name, objs, err, tc.wantErr)
		}
		// doctor asks about a repository that has one.
		if err := g.CheckLFS(context.Background()); err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: CheckLFS = %v, want git-lfs's own error", tc.name, err)
		}
	}
}
