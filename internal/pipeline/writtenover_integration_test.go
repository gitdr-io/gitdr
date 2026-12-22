//go:build integration

package pipeline_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"

	"gitdr.io/gitdr/internal/config"
	"gitdr.io/gitdr/internal/crypto"
	s3backend "gitdr.io/gitdr/internal/dest/s3"
	"gitdr.io/gitdr/internal/gitexec"
	"gitdr.io/gitdr/internal/pipeline"
	"gitdr.io/gitdr/internal/source"
)

// TestMinIOACopyWrittenOver does to a backup what whoever holds a key that can write is able to, in a
// real Object Lock store: other bytes over the bundle, twice, and a delete of the manifest and of its
// signature. The lock keeps the versions gitdr stored. The copy still restores and drills, and verify
// fails and names them.
func TestMinIOACopyWrittenOver(t *testing.T) {
	endpoint := s3Endpoint(t)
	region := envOr("AWS_REGION", "us-east-1")
	bucket := fmt.Sprintf("gitdr-itest-over-%d", time.Now().UnixNano()) // nothing in it can be deleted
	ctx := context.Background()
	t.Chdir(t.TempDir()) // the drill restores, and git must not find this repository around it
	provisionLockedBucket(ctx, t, endpoint, region, bucket)
	dst, err := s3backend.New(ctx, s3backend.Options{Bucket: bucket, Region: region, Endpoint: endpoint, UsePathStyle: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
	if err != nil {
		t.Fatal(err)
	}
	raw := awss3.NewFromConfig(awsCfg, func(o *awss3.Options) { o.BaseEndpoint, o.UsePathStyle = aws.String(endpoint), true })

	pubPEM, privPEM, err := crypto.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	signer, _ := crypto.ParsePrivateKey(privPEM)
	pub, _ := crypto.ParsePublicKey(pubPEM)
	conf := config.Default()
	conf.Destination.S3.Bucket = bucket
	conf.Destination.Retention = config.RetentionConfig{Mode: "COMPLIANCE", Days: 1}
	res, err := pipeline.Backup(ctx, pipeline.BackupDeps{
		Config: conf, Dest: dst, Git: gitexec.New(nil), SigningKey: signer, ToolVersion: "itest", Now: time.Now,
		Source: &fixtureSource{repos: []source.Repo{{
			Host: "github.com", Owner: "octo", Name: "hello", CloneURL: initFixtureRepo(t), DefaultBranch: "main",
		}}},
	})
	if err != nil {
		t.Fatal("backup:", err)
	}

	bundle := res.Manifest.Repos[0].Artifacts[slices.IndexFunc(res.Manifest.Repos[0].Artifacts, func(a pipeline.ArtifactInfo) bool { return a.Kind == "bundle" })].Key
	manifest, signature := res.ManifestKey, res.ManifestKey+".sig"
	want := map[string]pipeline.WrittenOver{}
	for _, key := range []string{bundle, manifest, signature} {
		head, err := raw.HeadObject(ctx, &awss3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		if err != nil {
			t.Fatal(err)
		}
		want[key] = pipeline.WrittenOver{Key: key, VersionID: aws.ToString(head.VersionId), Deleted: key != bundle}
	}

	// The store keeps its times in whole seconds or finer, and gitdr's version has to be the older.
	began := time.Now().Add(-time.Minute)
	for _, body := range []string{"not that bundle", "and not that one either"} {
		if _, err := raw.PutObject(ctx, &awss3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(bundle), Body: strings.NewReader(body)}); err != nil {
			t.Fatal("write over the bundle:", err)
		}
	}
	for _, key := range []string{manifest, signature} {
		if _, err := raw.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)}); err != nil {
			t.Fatal("delete:", err)
		}
	}
	if _, err := dst.Get(ctx, manifest); err == nil {
		t.Fatal("the manifest is still what the store answers with, so this shows nothing")
	}

	check := func(what string, over []pipeline.WrittenOver) {
		t.Helper()
		if len(over) != len(want) {
			t.Errorf("%s: writtenOver = %+v, want %d objects", what, over, len(want))
		}
		for _, w := range over {
			if w.At.Before(began) || w.At.After(time.Now().Add(time.Minute)) {
				t.Errorf("%s: %s was written over at %v, want about now", what, w.Key, w.At)
			}
			if w.At = (time.Time{}); w != want[w.Key] {
				t.Errorf("%s: %+v, want %+v", what, w, want[w.Key])
			}
		}
	}

	out := filepath.Join(t.TempDir(), "restored")
	restored, err := pipeline.Restore(ctx, pipeline.RestoreDeps{Dest: dst, Git: gitexec.New(nil), PublicKey: pub},
		pipeline.RestoreRequest{ManifestKey: manifest, Owner: "octo", Name: "hello", OutDir: out})
	if err != nil {
		t.Fatal("restore:", err)
	}
	check("restore", restored.WrittenOver)
	if b, err := os.ReadFile(filepath.Join(out, "README.md")); err != nil || !bytes.Equal(b, []byte("hello gitdr\n")) {
		t.Errorf("README.md came back as %q (%v)", b, err)
	}

	drilled, err := pipeline.Drill(ctx, pipeline.DrillDeps{Dest: dst, Git: gitexec.New(nil), PublicKey: pub, SigningKey: signer, ToolVersion: "itest"},
		pipeline.DrillRequest{ManifestKey: manifest, WorkDir: t.TempDir()})
	if err != nil {
		t.Fatal("drill:", err)
	}
	check("drill", drilled.Report.WrittenOver)

	verified, err := pipeline.Verify(ctx, pipeline.VerifyDeps{Dest: dst, PublicKey: pub, Concurrency: 4}, manifest)
	if err == nil || verified.SignatureValid {
		t.Errorf("verify: %v, %+v, want it to fail", err, verified)
	}
	check("verify", verified.WrittenOver)

	// Without the key nothing says which version is gitdr's, so a restore does not pick one.
	_, err = pipeline.Restore(ctx, pipeline.RestoreDeps{Dest: dst, Git: gitexec.New(nil)}, pipeline.RestoreRequest{
		Host: "github.com", Owner: "octo", Name: "hello", Date: res.Manifest.StartedAt.UTC().Format("2006-01-02"),
		OutDir: filepath.Join(t.TempDir(), "restored"),
	})
	if err == nil || errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "manifest.publicKeyPath") {
		t.Errorf("restore without the key: %v, want it refused, and what would let it look", err)
	}
}
