package cli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitdr.io/gitdr/internal/crypto"
	"gitdr.io/gitdr/internal/pipeline"
)

// Somebody wrote over the bundle of a copy and over a drill report, in a bucket that keeps what was
// there. restore and drill still get the repository and say what they read. verify fails, says that
// what gitdr stored is still there, and names the version. Each says it in its text and in its JSON.
func TestTheCommandsSayWhatWasWrittenOver(t *testing.T) {
	pubPEM, privPEM, err := crypto.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	signer, err := crypto.ParsePrivateKey(privPEM)
	if err != nil {
		t.Fatal(err)
	}
	pubPath := filepath.Join(t.TempDir(), "manifest-signing.pub")
	if err := os.WriteFile(pubPath, pubPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q", "-b", "main", "repo")
	git("-C", "repo", "-c", "user.name=t", "-c", "user.email=t@example.org", "commit", "-q", "--allow-empty", "-m", "one")
	git("-C", "repo", "bundle", "create", "-q", "../hello.bundle", "--all")
	stored, err := os.ReadFile("hello.bundle")
	if err != nil {
		t.Fatal(err)
	}

	const (
		bundle   = "github.com/octo/hello/2026-06-13/hello.bundle"
		manifest = "github.com/octo/manifests/20260613T120000Z.manifest.json"
		report   = "github.com/octo/drills/20260613T130000Z.drill.json"
	)
	at := time.Date(2026, 6, 13, 12, 0, 0, 0, time.UTC)
	m := pipeline.Manifest{
		Schema: pipeline.ManifestSchema, RunID: "20260613T120000Z-000000000000", Status: pipeline.StatusSuccess,
		Source: pipeline.SourceInfo{Type: "github", Host: "github.com"}, StartedAt: at, FinishedAt: at,
		Repos: []pipeline.RepoEntry{{Slug: "octo/hello", Status: pipeline.StatusSuccess, Artifacts: []pipeline.ArtifactInfo{
			{Kind: "bundle", Key: bundle, Size: int64(len(stored)), SHA256: crypto.SHA256Bytes(stored)},
		}}},
	}
	canon, err := m.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	drilled, err := json.Marshal(pipeline.DrillReport{
		Schema: pipeline.DrillSchema, DrillID: "20260613T130000Z-000000000000", ManifestKey: manifest, ManifestSigned: true,
		FinishedAt: at.Add(time.Hour), Status: pipeline.StatusSuccess, Eligible: 1, Drilled: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	sign := func(doc []byte) []byte { return []byte(base64.StdEncoding.EncodeToString(crypto.Sign(signer, doc))) }
	bucket := newSlowBucket(t, 0, map[string][]byte{
		manifest: canon, manifest + ".sig": sign(canon), report + ".sig": sign(drilled),
		bundle: []byte("not that bundle"), report: []byte("not that report"),
	})
	bucket.under = map[string][]byte{bundle: stored, report: drilled}
	cfg := verifyConfig(t, bucket.URL, pubPath, "")

	const (
		inJSON = `"writtenOver": [
    {
      "key": "KEY",
      "versionId": "first",
      "at": "2026-06-20T03:04:05Z"
    }
  ]`
		read    = `KEY was written over at 2026-06-20T03:04:05Z. What gitdr stored was still there, as version "first", and that is what was read` + "\n"
		finding = `KEY: written over at 2026-06-20T03:04:05Z. What gitdr stored is still there, as version "first"`
	)
	for _, tc := range []struct {
		args       []string
		code       int
		key        string
		text, json string // what each output has to have in it
	}{
		{
			args: []string{"restore", "-manifest", manifest, "-repo", "octo/hello"}, key: bundle,
			text: "\nnote: " + read, json: inJSON,
		},
		{
			args: []string{"drill", "-manifest", manifest, "-no-report"}, key: bundle,
			text: "drill success: all 1 repositories restored from " + manifest + "\nnote: " + read, json: inJSON,
		},
		{
			args: []string{"verify", "-manifest", manifest}, key: bundle, code: 1,
			text: "signature valid: true, artifacts 0/1 ok\n  FAIL " + finding + "\n" +
				"note: restore and drill read what gitdr stored from underneath, so an object that was only written over does not stop them\n",
			json: strings.ReplaceAll(`"failures": [
    "`+finding+`"
  ],
  `, `"first"`, `\"first\"`) + inJSON,
		},
		{
			args: []string{"verify", "-drill", report}, key: report, code: 1,
			text: "FAIL " + read + "the report says: success, all 1 repositories restored from " + manifest + "\n",
			json: inJSON,
		},
	} {
		for output, want := range map[string]string{"text": tc.text, "json": tc.json} {
			t.Run(tc.args[0]+" "+tc.args[1]+" "+output, func(t *testing.T) {
				args := append(tc.args[:len(tc.args):len(tc.args)], "-config", cfg, "-output", output)
				if tc.args[0] == "restore" {
					args = append(args, "-out", filepath.Join(t.TempDir(), "restored"))
				}
				code := -1
				var logged string
				out := captureStdout(t, func() {
					logged = captureStderr(t, func() { code = Run(context.Background(), args) })
				})
				if code != tc.code {
					t.Errorf("exit %d, want %d\n%s%s", code, tc.code, out, logged)
				}
				if want := strings.ReplaceAll(want, "KEY", tc.key); !strings.Contains(out, want) {
					t.Errorf("printed:\n%s\nwant in it:\n%s", out, want)
				}
			})
		}
	}
}
