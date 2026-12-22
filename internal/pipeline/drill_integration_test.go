//go:build integration

package pipeline_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"

	"gitdr.io/gitdr/internal/config"
	"gitdr.io/gitdr/internal/crypto"
	s3backend "gitdr.io/gitdr/internal/dest/s3"
	"gitdr.io/gitdr/internal/gitexec"
	"gitdr.io/gitdr/internal/logging"
	"gitdr.io/gitdr/internal/pipeline"
	"gitdr.io/gitdr/internal/source"
)

// TestMinIODrillReportIsLocked runs a backup and a drill against a real Object Lock store and
// reads back the retention the drill report and its signature hold.
//
// The bucket has Object Lock and no default retention, as a Backblaze B2 bucket has unless one is
// set, and gitdr's own e2e bucket there has none. An object written without lock headers holds
// nothing on such a bucket, so the report is locked only if gitdr locks it. On the bucket the
// other tests use, with a default rule, the store would lock it either way and this would prove
// nothing.
func TestMinIODrillReportIsLocked(t *testing.T) {
	endpoint := s3Endpoint(t)
	bucket := envOr("GITDR_TEST_S3_UNRULED_BUCKET", "gitdr-itest-unruled")
	region := envOr("AWS_REGION", "us-east-1")
	ctx := context.Background()
	t.Chdir(t.TempDir()) // the drill restores, and git must not find this repository around it

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
	if err != nil {
		t.Fatal(err)
	}
	raw := awss3.NewFromConfig(awsCfg, func(o *awss3.Options) { o.BaseEndpoint, o.UsePathStyle = aws.String(endpoint), true })
	if _, err := raw.CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: aws.String(bucket), ObjectLockEnabledForBucket: aws.Bool(true)}); err != nil && !isAlreadyExists(err) {
		t.Fatalf("create bucket: %v", err)
	}
	lock, err := raw.GetObjectLockConfiguration(ctx, &awss3.GetObjectLockConfigurationInput{Bucket: aws.String(bucket)})
	if err != nil {
		t.Fatalf("lock configuration: %v", err)
	}
	if c := lock.ObjectLockConfiguration; c == nil || c.ObjectLockEnabled != s3types.ObjectLockEnabledEnabled || c.Rule != nil {
		t.Fatalf("bucket %s must have Object Lock and no default retention, or this proves nothing: %+v", bucket, c)
	}

	dst, err := s3backend.New(ctx, s3backend.Options{Bucket: bucket, Region: region, Endpoint: endpoint, UsePathStyle: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Unique: nothing here can be deleted, so the keys of one run must never meet another's.
	repo := source.Repo{
		Host: "github.com", Owner: fmt.Sprintf("drill-%d", time.Now().UnixNano()), Name: "hello",
		CloneURL: initFixtureRepo(t), DefaultBranch: "main",
	}
	pubPEM, privPEM, err := crypto.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	signer, _ := crypto.ParsePrivateKey(privPEM)
	pub, _ := crypto.ParsePublicKey(pubPEM)

	conf := config.Default()
	conf.Destination.S3.Bucket = bucket
	conf.Destination.Retention = config.RetentionConfig{Mode: "COMPLIANCE", Days: 1}
	conf.Source.Repo = repo.Slug()

	res, err := pipeline.Backup(ctx, pipeline.BackupDeps{
		Config: conf, Source: &fixtureSource{repos: []source.Repo{repo}}, Dest: dst, Git: gitexec.New(nil),
		SigningKey: signer, ToolVersion: "itest", Now: time.Now,
	})
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	drill, err := pipeline.Drill(ctx, pipeline.DrillDeps{
		Dest: dst, Git: gitexec.New(nil), PublicKey: pub, SigningKey: signer,
		Retention: conf.Destination.Retention, ToolVersion: "itest",
	}, pipeline.DrillRequest{ManifestKey: res.ManifestKey, WorkDir: t.TempDir()})
	if err != nil {
		t.Fatalf("drill: %v", err)
	}
	if drill.ReportKey == "" {
		t.Fatal("no report was stored")
	}

	held := func(key string) (s3types.ObjectLockRetentionMode, time.Time, bool) {
		out, err := raw.GetObjectRetention(ctx, &awss3.GetObjectRetentionInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		if err != nil {
			t.Errorf("%s holds no retention: %v", key, err)
			return "", time.Time{}, false
		}
		return out.Retention.Mode, aws.ToTime(out.Retention.RetainUntilDate), true
	}
	// The copy the report proves, as the baseline: COMPLIANCE, a day from the backup.
	for _, a := range res.Manifest.Repos[0].Artifacts {
		if mode, _, ok := held(a.Key); ok && mode != s3types.ObjectLockRetentionModeCompliance {
			t.Errorf("the artifact %s is held %s, want COMPLIANCE", a.Key, mode)
		}
	}
	want := drill.Report.FinishedAt.Add(24 * time.Hour)
	for _, key := range []string{drill.ReportKey, drill.ReportKey + ".sig"} {
		mode, until, ok := held(key)
		if !ok {
			continue
		}
		if mode != s3types.ObjectLockRetentionModeCompliance || until.Before(want.Add(-2*time.Second)) || until.After(want.Add(2*time.Second)) {
			t.Errorf("%s is held %s until %s; want COMPLIANCE until a day after the drill finished, %s", key, mode, until, want)
		}
	}
}

// TestMinIODrillCoversEveryNight runs three nights against a real Object Lock store and drills each:
// one that copies everything, one on which a single repository has changed, and one on which none has
// and the bundle of one is gone.
//
// The bundle goes the way one goes from a real bucket. Its version is locked and stays, a delete
// marker covers it, and from then on the store lists the folder without it. That is what the next run
// has to go by, and an in-memory store does not have it.
func TestMinIODrillCoversEveryNight(t *testing.T) {
	endpoint := s3Endpoint(t)
	bucket := envOr("GITDR_TEST_S3_BUCKET", "gitdr-itest")
	region := envOr("AWS_REGION", "us-east-1")
	ctx := context.Background()
	t.Chdir(t.TempDir()) // the drills restore, and git must not find this repository around them

	provisionLockedBucket(ctx, t, endpoint, region, bucket)
	dst, err := s3backend.New(ctx, s3backend.Options{Bucket: bucket, Region: region, Endpoint: endpoint, UsePathStyle: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	pub, signer := drillKeys(t)
	owner := fmt.Sprintf("nights-%d", time.Now().UnixNano()) // unique, since nothing here can be deleted
	still, moved, lost := owner+"/still", owner+"/moved", owner+"/lost"
	movedDir := initFixtureRepo(t)
	repos := append(slugRepos("github.com", initFixtureRepo(t), still, lost), slugRepos("github.com", movedDir, moved)...)

	conf := config.Default()
	conf.Destination.S3.Bucket = bucket
	// A run relies on a copy for a third of the retention, so nine days let the third night rely on
	// the first one's. The nights are in the past, and a lock has to end in the future.
	conf.Destination.Retention = config.RetentionConfig{Mode: "COMPLIANCE", Days: 9}
	third := time.Now().UTC()
	backup := func(at time.Time) (*pipeline.BackupResult, string) {
		t.Helper()
		var logged bytes.Buffer
		res, err := pipeline.Backup(ctx, pipeline.BackupDeps{
			Config: conf, Source: &fixtureSource{repos: repos}, Dest: dst, Git: gitexec.New(nil),
			SigningKey: signer, ToolVersion: "itest", Now: func() time.Time { return at },
			Logger: logging.New("info", "json", &logged),
		})
		if err != nil {
			t.Fatalf("backup at %s: %v", at, err)
		}
		return res, logged.String()
	}
	// drill restores what the run relied on, files the signed report, and returns the report once its
	// signature is checked. A report is named for the second it finished, so each drill has a minute
	// of its own.
	drills := 0
	drill := func(run *pipeline.BackupResult) (*pipeline.DrillReport, error) {
		t.Helper()
		drills++
		at := third.Add(time.Duration(drills) * time.Minute)
		res, err := pipeline.Drill(ctx, pipeline.DrillDeps{
			Dest: dst, Git: gitexec.New(nil), PublicKey: pub, SigningKey: signer,
			Retention: conf.Destination.Retention, ToolVersion: "itest", Now: func() time.Time { return at },
		}, pipeline.DrillRequest{ManifestKey: run.ManifestKey, WorkDir: t.TempDir()})
		if res == nil || res.ReportKey == "" {
			t.Fatalf("drill of %s filed no report: %v", run.ManifestKey, err)
		}
		if v, err := pipeline.VerifyDrill(ctx, pipeline.VerifyDeps{Dest: dst, PublicKey: pub}, res.ReportKey); err != nil || v.Eligible != 3 || v.Drilled != 3 {
			t.Errorf("the stored report of %s: %v, %+v; want it signed and over 3 of 3", run.ManifestKey, err, v)
		}
		return res.Report, err
	}
	// restored fails unless every repository came back whole, each from the manifest in from, or from
	// the drilled one where from says "".
	restored := func(night string, r *pipeline.DrillReport, err error, from map[string]string) {
		t.Helper()
		if err != nil || r.Eligible != 3 || r.Drilled != 3 || len(r.Repos) != 3 {
			t.Errorf("%s: %v, eligible %d, drilled %d, %d in the report; want 3 of 3 restored", night, err, r.Eligible, r.Drilled, len(r.Repos))
		}
		for _, repo := range r.Repos {
			if repo.Status != pipeline.StatusSuccess || repo.SourceMatch == nil || !*repo.SourceMatch {
				t.Errorf("%s: %s = %s %q, want it restored and matched to its source", night, repo.Slug, repo.Status, repo.Error)
			}
			if repo.CopyManifestKey != from[repo.Slug] {
				t.Errorf("%s: the copy of %s is in %q, want %q", night, repo.Slug, repo.CopyManifestKey, from[repo.Slug])
			}
		}
	}

	first, _ := backup(third.AddDate(0, 0, -2))
	report, err := drill(first)
	restored("the first night", report, err, map[string]string{})

	commit(t, movedDir, "second.txt", "more")
	second, _ := backup(third.AddDate(0, 0, -1))
	report, err = drill(second)
	restored("one change", report, err, map[string]string{still: first.ManifestKey, lost: first.ManifestKey})

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
	if err != nil {
		t.Fatal(err)
	}
	raw := awss3.NewFromConfig(awsCfg, func(o *awss3.Options) { o.BaseEndpoint, o.UsePathStyle = aws.String(endpoint), true })
	gone := entryFor(t, first, lost).Artifacts[0].Key
	if out, err := raw.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(gone)}); err != nil || !aws.ToBool(out.DeleteMarker) {
		t.Fatalf("delete %s: %v, want a delete marker over the locked version: %+v", gone, err, out)
	}

	// Until the repository is copied again, a drill of the second night says what is wrong with it.
	report, err = drill(second)
	if !errors.Is(err, pipeline.ErrDrillFailures) {
		t.Errorf("a drill that relies on the deleted bundle = %v, want %v", err, pipeline.ErrDrillFailures)
	}
	for _, repo := range report.Repos {
		if failed := repo.Status == pipeline.StatusFailed; failed != (repo.Slug == lost) {
			t.Errorf("%s = %s %q, want only %s failed", repo.Slug, repo.Status, repo.Error, lost)
		}
	}

	last, logs := backup(third)
	for slug, want := range map[string]string{still: pipeline.StatusSkipped, moved: pipeline.StatusSkipped, lost: pipeline.StatusSuccess} {
		if e := entryFor(t, last, slug); e.Status != want {
			t.Errorf("the third night: %s = %s %q, want %s", slug, e.Status, e.Reason, want)
		}
	}
	if got := warnings(t, logs, lost); len(got) != 1 || !strings.Contains(got[0], gone) {
		t.Errorf("want one warning that names %s and %s:\n%s", lost, gone, logs)
	}
	report, err = drill(last)
	restored("no change, and a copy made again", report, err, map[string]string{still: first.ManifestKey, moved: second.ManifestKey})
}
