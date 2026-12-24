package pipeline_test

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gitdr.io/gitdr/internal/crypto"
	"gitdr.io/gitdr/internal/gitexec"
	"gitdr.io/gitdr/internal/pipeline"
	"gitdr.io/gitdr/internal/source"
)

// The checksum file beside a bundle, for whoever restores without the public key.
//
// v0.1.22 to v0.1.28 could write it with no checksum in it. The uploads go largest first, and the list
// that was sorted for that could share its array with the list the bundle's checksum was read from
// afterwards. With LFS objects, and a bundle smaller than both the LFS archive and the metadata, the
// bundle was no longer in the part that was read.

// sizedMetadata is a source whose metadata takes about size bytes.
type sizedMetadata struct {
	*fixtureSource
	size int
}

func (s sizedMetadata) FetchMetadata(context.Context, source.Repo) ([]byte, error) {
	return []byte(`{"schema":"gitdr.meta/v0","issues":"` + strings.Repeat("i", s.size) + `"}`), nil
}

// copyOf backs octo/hello up from dir, with metadata of about size bytes.
func copyOf(t *testing.T, dir string, size int, signer ed25519.PrivateKey, encKey []byte) *memDest {
	t.Helper()
	md := newMemDest(true)
	res, err := pipeline.Backup(context.Background(), pipeline.BackupDeps{
		Config: testConfig(), Source: sizedMetadata{&fixtureSource{repos: slugRepos("github.com", dir, "octo/hello")}, size},
		Dest: md, Git: gitexec.New(nil), SigningKey: signer, EncryptionKey: encKey, ToolVersion: "test", Now: fixedClock(),
	})
	if err != nil {
		t.Fatalf("backup: %v: %+v", err, res)
	}
	return md
}

// restoreCopy restores what copyOf made, with pub or without a key, and returns where it went.
func restoreCopy(t *testing.T, md *memDest, pub ed25519.PublicKey, encKey []byte) (string, error) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "restored")
	_, err := pipeline.Restore(context.Background(), pipeline.RestoreDeps{
		Dest: md, Git: gitexec.New(nil), PublicKey: pub, EncryptionKey: encKey,
	}, pipeline.RestoreRequest{Host: "github.com", Owner: "octo", Name: "hello", Date: "2026-06-13", OutDir: out})
	return out, err
}

const helloCopy = "github.com/octo/hello/2026-06-13/hello"

func TestTheChecksumFileIsOfTheStoredBundle(t *testing.T) {
	requireLFS(t)
	withLFS, _ := initLFSFixture(t)
	withoutLFS := initFixtureRepo(t)
	encKey := bytes.Repeat([]byte{7}, 32)

	for _, tc := range []struct {
		name     string
		dir      string
		metadata int
		sizes    []string // what the copy has, the largest first
	}{
		{"LFS, and the bundle is the smallest", withLFS, 20_000, []string{".lfs.tar", ".meta.json", ".bundle"}},
		{"LFS, the metadata is the largest and the bundle the smallest", withLFS, 200_000, []string{".meta.json", ".lfs.tar", ".bundle"}},
		{"LFS, and the metadata is the smallest", withLFS, 10, []string{".lfs.tar", ".bundle", ".meta.json"}},
		{"no LFS, and the bundle is the smallest", withoutLFS, 20_000, []string{".meta.json", ".bundle"}},
		{"no LFS, and the metadata is the smallest", withoutLFS, 10, []string{".bundle", ".meta.json"}},
	} {
		for how, encKey := range map[string][]byte{"in the clear": nil, "encrypted": encKey} {
			t.Run(tc.name+", "+how, func(t *testing.T) {
				t.Chdir(t.TempDir())
				_, signer := drillKeys(t)
				md := copyOf(t, tc.dir, tc.metadata, signer, encKey)

				// The copy is the one the case is about.
				var stored []string
				for _, name := range []string{".bundle", ".lfs.tar", ".meta.json"} {
					if _, ok := md.objs[helloCopy+name]; ok {
						stored = append(stored, name)
					}
				}
				slices.SortFunc(stored, func(a, b string) int {
					return cmp.Compare(len(md.objs[helloCopy+b]), len(md.objs[helloCopy+a]))
				})
				if !slices.Equal(stored, tc.sizes) {
					t.Fatalf("the copy by size is %v, and this case needs %v", stored, tc.sizes)
				}

				got := md.objs[helloCopy+".sha256"]
				if encKey != nil {
					var plain bytes.Buffer
					if err := crypto.Decrypt(&plain, bytes.NewReader(got), encKey); err != nil {
						t.Fatal(err)
					}
					got = plain.Bytes()
				}
				if want := crypto.SHA256Bytes(md.objs[helloCopy+".bundle"]) + "  hello.bundle\n"; string(got) != want {
					t.Errorf("hello.sha256 says %q, want %q", got, want)
				}
				if _, err := restoreCopy(t, md, nil, encKey); err != nil {
					t.Errorf("a restore without the public key: %v", err)
				}
			})
		}
	}
}

// A copy that was written with such a file stays as it is, since nothing is written over. Without the
// public key nothing says that its bundle is whole, and the restore fails, with what to do about it.
func TestARestoreSaysThatTheChecksumFileHoldsNoChecksum(t *testing.T) {
	t.Chdir(t.TempDir())
	dir := initFixtureRepo(t)
	const byWhom = "v0.1.22 to v0.1.28"

	for _, encKey := range [][]byte{nil, bytes.Repeat([]byte{7}, 32)} {
		pub, signer := drillKeys(t)
		md := copyOf(t, dir, 10, signer, encKey)
		sum := crypto.SHA256Bytes(md.objs[helloCopy+".bundle"])
		for _, tc := range []struct {
			name, holds string
			ours        bool // written so by a release
		}{
			{"what those releases wrote", "  hello.bundle\n", true},
			{"nothing", "", false},
			{"a page of something else", "<html><body>moved</body></html>", false},
			{"a checksum that lost its last digit", sum[:63] + "  hello.bundle\n", false},
			{"64 characters that are no digits", strings.Repeat("x", 64) + "  hello.bundle\n", false},
		} {
			stored := []byte(tc.holds)
			if encKey != nil {
				var sealed bytes.Buffer
				if err := crypto.Encrypt(&sealed, bytes.NewReader(stored), encKey); err != nil {
					t.Fatal(err)
				}
				stored = sealed.Bytes()
			}
			md.objs[helloCopy+".sha256"] = stored

			out, err := restoreCopy(t, md, nil, encKey)
			if err == nil {
				t.Errorf("%s: a restore without the public key passed", tc.name)
				continue
			}
			for _, want := range []string{helloCopy + ".sha256 holds no checksum", "manifest.publicKeyPath"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%s: the error does not say %q: %v", tc.name, want, err)
				}
			}
			if got := strings.Contains(err.Error(), byWhom); got != tc.ours {
				t.Errorf("%s: names the releases that wrote it: %v, want %v: %v", tc.name, got, tc.ours, err)
			}
			if _, statErr := os.Stat(out); !errors.Is(statErr, fs.ErrNotExist) {
				t.Errorf("%s: something was restored all the same (%v)", tc.name, statErr)
			}

			// With the key the bundle is checked against the signed manifest, whatever the file says.
			if _, err := restoreCopy(t, md, pub, encKey); err != nil {
				t.Errorf("%s: a restore with the public key: %v", tc.name, err)
			}
		}

		// A checksum of something else is still a mismatch.
		if encKey == nil {
			md.objs[helloCopy+".sha256"] = []byte(crypto.SHA256Bytes([]byte("another")) + "  hello.bundle\n")
			if _, err := restoreCopy(t, md, nil, nil); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
				t.Errorf("a checksum of something else: %v, want a mismatch", err)
			}
		}
	}
}
