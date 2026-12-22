// Package config loads configuration with precedence defaults < YAML < GITDR_* env.
// Secrets never come from YAML, only env or a mounted file by path, and are wrapped
// in redact.Secret so they can't leak into logs.
package config

import (
	"errors"
	"fmt"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"gitdr.io/gitdr/internal/redact"
)

// Config is the full gitdr configuration.
type Config struct {
	Source      SourceConfig      `yaml:"source"`
	Destination DestinationConfig `yaml:"destination"`
	Backup      BackupConfig      `yaml:"backup"`
	Manifest    ManifestConfig    `yaml:"manifest"`
	Metrics     MetricsConfig     `yaml:"metrics"`
	Encryption  EncryptionConfig  `yaml:"encryption"`
	WORM        WORMConfig        `yaml:"worm"`
	Log         LogConfig         `yaml:"log"`
}

// SourceConfig configures the VCS source.
type SourceConfig struct {
	Type    string       `yaml:"type"`    // "github" (only backend in this build)
	BaseURL string       `yaml:"baseURL"` // empty = github.com; GHES sets https://host/api/v3 (M2+)
	Repo    string       `yaml:"repo"`    // single-repo selector "owner/name" (walking skeleton)
	Include []string     `yaml:"include"`
	Exclude []string     `yaml:"exclude"`
	GitHub  GitHubConfig `yaml:"github"`
	GitLab  GitLabConfig `yaml:"gitlab"`
}

// GitLabConfig holds the GitLab read-scoped access token (env only; never YAML).
type GitLabConfig struct {
	Token redact.Secret `yaml:"-"`
}

// GitHubConfig holds the GitHub credential, which is one of two things: a GitHub App (appID,
// installationID and its private key), or a file holding an installation token somebody else
// minted. The private key is supplied via env (GITDR_GITHUB_APP_PRIVATE_KEY) or a file at
// PrivateKeyPath.
type GitHubConfig struct {
	AppID          int64         `yaml:"appID"`
	InstallationID int64         `yaml:"installationID"`
	PrivateKeyPath string        `yaml:"privateKeyPath"`
	PrivateKey     redact.Secret `yaml:"-"` // injected from env only; never from YAML
	// TokenPath names a file holding an installation token, used instead of the App key. It
	// is a path, not a secret: the file is read by the source before every request and never
	// here, so a caller can replace it during a run. SPEC §3, "GitHub token file".
	TokenPath string `yaml:"tokenPath"`
	// MaxRateLimitWait bounds how long one run spends waiting for GitHub's rate limits, as a Go
	// duration such as 90m. Zero, the default, means the source's own: one hour. SPEC §6.
	MaxRateLimitWait time.Duration `yaml:"maxRateLimitWait"`
}

// DestinationConfig configures the storage destination.
type DestinationConfig struct {
	Type      string          `yaml:"type"` // "s3" (AWS + S3-compatible) | "gcs" | "azure"
	S3        S3Config        `yaml:"s3"`
	GCS       GCSConfig       `yaml:"gcs"`
	Azure     AzureConfig     `yaml:"azure"`
	Retention RetentionConfig `yaml:"retention"`
}

// GCSConfig configures the Google Cloud Storage backend.
type GCSConfig struct {
	Bucket   string `yaml:"bucket"`
	Endpoint string `yaml:"endpoint"` // empty = real GCS; set for an emulator
}

// AzureConfig configures the Azure Blob backend. The connection string is a secret
// (env only); real Azure uses DefaultAzureCredential with account/endpoint.
type AzureConfig struct {
	Account          string        `yaml:"account"`
	Container        string        `yaml:"container"`
	Endpoint         string        `yaml:"endpoint"`
	ConnectionString redact.Secret `yaml:"-"`
	// SubscriptionID and ResourceGroup locate the storage account in Azure Resource Manager,
	// the only API that reports whether the container's immutability policy is locked.
	// Optional; without them gitdr cannot confirm immutability on Azure and says unknown.
	SubscriptionID string `yaml:"subscriptionID"`
	ResourceGroup  string `yaml:"resourceGroup"`
}

// S3Config configures the S3 (and S3-compatible) backend.
type S3Config struct {
	Bucket       string `yaml:"bucket"`
	Region       string `yaml:"region"`
	Endpoint     string `yaml:"endpoint"`     // empty = AWS; MinIO/Wasabi/B2 set their endpoint
	UsePathStyle bool   `yaml:"usePathStyle"` // true for MinIO and most S3-compatible stores
	// MultipartThreshold and PartSize are in bytes. An object larger than the threshold (0: 4 GiB)
	// is written in parts of at least PartSize (0: 64 MiB). Each is 5 MiB to 5 GiB when set. They
	// exist so a test can write in parts without writing gigabytes.
	MultipartThreshold int64 `yaml:"multipartThreshold"`
	PartSize           int64 `yaml:"partSize"`
}

// The bounds on a part, which are S3's, and so on both multipart settings.
const (
	minS3PartSize = 5 << 20
	maxS3PartSize = 5 << 30
)

// RetentionConfig configures object-lock retention applied to every write.
type RetentionConfig struct {
	Mode string `yaml:"mode"` // COMPLIANCE (default) | GOVERNANCE
	Days int    `yaml:"days"` // retain-until = now + Days
}

// BackupConfig configures fan-out across repositories.
type BackupConfig struct {
	Concurrency int  `yaml:"concurrency"` // parallel repos, and artifacts verify reads at once; default 4
	Resume      bool `yaml:"resume"`      // skip repos a manifest records as copied on the run date
	LFS         bool `yaml:"lfs"`         // fetch Git LFS objects; default true
	// MaxRepoSize is the most one repository may take, its git data and its LFS objects together.
	// One over it fails and the others go on. Zero, the default, is no limit. SPEC §6.
	MaxRepoSize Size `yaml:"maxRepoSize"`
	// Recopy names repositories the run copies even when their refs have not moved, each exactly
	// as the manifest names it: owner/name, or group/subgroup/name on GitLab. --recopy and
	// GITDR_BACKUP_RECOPY take a comma-separated list. A copy made earlier the same UTC date is not
	// replaced, since its keys are create-only. SPEC §11.
	Recopy []string `yaml:"recopy"`
}

// ManifestConfig configures run-manifest signing/verification keys. The signing key
// is supplied via env (GITDR_MANIFEST_SIGNING_KEY) or a file at SigningKeyPath.
type ManifestConfig struct {
	SigningKeyPath string        `yaml:"signingKeyPath"`
	PublicKeyPath  string        `yaml:"publicKeyPath"`
	SigningKey     redact.Secret `yaml:"-"` // injected from env only; never from YAML
}

// MetricsConfig configures Prometheus textfile-collector output.
type MetricsConfig struct {
	// TextfilePath is the .prom file node_exporter's textfile collector scrapes.
	// Empty disables metrics output.
	TextfilePath string `yaml:"textfilePath"`
}

// EncryptionConfig configures optional client-side envelope encryption. The key is a
// 32-byte AES-256 KEK supplied via env (GITDR_ENCRYPTION_KEY), never YAML.
type EncryptionConfig struct {
	Enabled bool          `yaml:"enabled"`
	Key     redact.Secret `yaml:"-"`
}

// WORMConfig configures the immutability check. WORM is recommended, not required.
type WORMConfig struct {
	// Require maps to --require-worm. Default false: if the destination is not provably
	// immutable, gitdr warns loudly and proceeds. Set true to fail closed instead.
	Require bool `yaml:"require"`
}

// LogConfig configures structured logging.
type LogConfig struct {
	Level  string `yaml:"level"`  // debug|info|warn|error
	Format string `yaml:"format"` // json|text
}

// Default returns the built-in default configuration.
func Default() *Config {
	return &Config{
		Source: SourceConfig{Type: "github"},
		Destination: DestinationConfig{
			Type:      "s3",
			Retention: RetentionConfig{Mode: "COMPLIANCE", Days: 30},
		},
		Backup: BackupConfig{Concurrency: 4, Resume: true, LFS: true},
		WORM:   WORMConfig{Require: false},
		Log:    LogConfig{Level: "info", Format: "json"},
	}
}

// Load reads config from file (may be empty for "defaults + env only"), then applies
// environment overrides. A key or a value it cannot read is an error (strict.go). The secrets it
// reads from the environment leave it (envReader.secret), so a second Load in the same process
// finds none there.
func Load(file string) (*Config, error) {
	c := Default()
	if file != "" {
		b, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("read config %q: %w", file, err)
		}
		if err := decodeFile(b, c); err != nil {
			return nil, fmt.Errorf("parse config %q: %w", file, err)
		}
	}
	env := envReader{lookup: os.LookupEnv}
	env.readInto(c)
	if err := errors.Join(env.errs...); err != nil {
		return nil, err
	}
	return c, nil
}

// readInto applies the environment to c. Every GITDR_ variable of a setting is named here once.
func (r *envReader) readInto(c *Config) {
	r.text(&c.Source.Type, "SOURCE_TYPE")
	r.text(&c.Source.BaseURL, "SOURCE_BASEURL")
	r.text(&c.Source.Repo, "SOURCE_REPO")
	r.list(&c.Source.Include, "SOURCE_INCLUDE")
	r.list(&c.Source.Exclude, "SOURCE_EXCLUDE")
	envValue(r, &c.Source.GitHub.AppID, "SOURCE_GITHUB_APPID", parseInt64)
	envValue(r, &c.Source.GitHub.InstallationID, "SOURCE_GITHUB_INSTALLATIONID", parseInt64)
	r.text(&c.Source.GitHub.PrivateKeyPath, "SOURCE_GITHUB_PRIVATEKEYPATH")
	r.secret(&c.Source.GitHub.PrivateKey, "GITHUB_APP_PRIVATE_KEY")
	r.text(&c.Source.GitHub.TokenPath, "SOURCE_GITHUB_TOKENPATH")
	envValue(r, &c.Source.GitHub.MaxRateLimitWait, "SOURCE_GITHUB_MAXRATELIMITWAIT", time.ParseDuration)
	r.secret(&c.Source.GitLab.Token, "GITLAB_TOKEN")

	r.text(&c.Destination.Type, "DESTINATION_TYPE")
	r.text(&c.Destination.S3.Bucket, "DESTINATION_S3_BUCKET")
	r.text(&c.Destination.S3.Region, "DESTINATION_S3_REGION")
	r.text(&c.Destination.S3.Endpoint, "DESTINATION_S3_ENDPOINT")
	envValue(r, &c.Destination.S3.UsePathStyle, "DESTINATION_S3_USEPATHSTYLE", strconv.ParseBool)
	envValue(r, &c.Destination.S3.MultipartThreshold, "DESTINATION_S3_MULTIPARTTHRESHOLD", parseInt64)
	envValue(r, &c.Destination.S3.PartSize, "DESTINATION_S3_PARTSIZE", parseInt64)
	r.text(&c.Destination.GCS.Bucket, "DESTINATION_GCS_BUCKET")
	r.text(&c.Destination.GCS.Endpoint, "DESTINATION_GCS_ENDPOINT")
	r.text(&c.Destination.Azure.Account, "DESTINATION_AZURE_ACCOUNT")
	r.text(&c.Destination.Azure.Container, "DESTINATION_AZURE_CONTAINER")
	r.text(&c.Destination.Azure.Endpoint, "DESTINATION_AZURE_ENDPOINT")
	r.secret(&c.Destination.Azure.ConnectionString, "DESTINATION_AZURE_CONNECTIONSTRING")
	r.text(&c.Destination.Azure.SubscriptionID, "DESTINATION_AZURE_SUBSCRIPTIONID")
	r.text(&c.Destination.Azure.ResourceGroup, "DESTINATION_AZURE_RESOURCEGROUP")
	r.text(&c.Destination.Retention.Mode, "DESTINATION_RETENTION_MODE")
	envValue(r, &c.Destination.Retention.Days, "DESTINATION_RETENTION_DAYS", strconv.Atoi)

	envValue(r, &c.Backup.Concurrency, "BACKUP_CONCURRENCY", strconv.Atoi)
	envValue(r, &c.Backup.Resume, "BACKUP_RESUME", strconv.ParseBool)
	envValue(r, &c.Backup.LFS, "BACKUP_LFS", strconv.ParseBool)
	envValue(r, &c.Backup.MaxRepoSize, "BACKUP_MAXREPOSIZE", parseSize)
	r.list(&c.Backup.Recopy, "BACKUP_RECOPY")

	r.text(&c.Manifest.SigningKeyPath, "MANIFEST_SIGNINGKEYPATH")
	r.text(&c.Manifest.PublicKeyPath, "MANIFEST_PUBLICKEYPATH")
	r.secret(&c.Manifest.SigningKey, "MANIFEST_SIGNING_KEY")

	r.text(&c.Metrics.TextfilePath, "METRICS_TEXTFILEPATH")
	envValue(r, &c.Encryption.Enabled, "ENCRYPTION_ENABLED", strconv.ParseBool)
	r.secret(&c.Encryption.Key, "ENCRYPTION_KEY")

	envValue(r, &c.WORM.Require, "WORM_REQUIRE", strconv.ParseBool)
	r.text(&c.Log.Level, "LOG_LEVEL")
	r.text(&c.Log.Format, "LOG_FORMAT")
}

// azureAccount is Azure's rule for a storage account name.
var azureAccount = regexp.MustCompile(`^[a-z0-9]{3,24}$`)

// Validate checks structural validity. Credential presence is checked by the source
// and destination constructors at the point of use, and Validate opens no file: verify,
// restore and drill call it and never build a source, so they never touch the GitHub token
// file.
func (c *Config) Validate() error {
	switch c.Source.Type {
	case "github", "gitlab":
	default:
		return fmt.Errorf("source.type %s unsupported (github | gitlab)", shown(c.Source.Type))
	}
	// A malformed pattern matches nothing, so a repository it was meant to include would go without
	// a backup, and the sources drop the error.
	for _, pattern := range slices.Concat(c.Source.Include, c.Source.Exclude) {
		if _, err := path.Match(pattern, ""); err != nil {
			return fmt.Errorf("source.include or source.exclude: %q is not a valid pattern", pattern)
		}
	}
	return c.ValidateDestination()
}

// ValidateLog checks the log block. It is apart from Validate because the log is built before
// anything else is checked, with --log-level and --log-format already applied.
func (c *Config) ValidateLog() error {
	switch strings.ToLower(strings.TrimSpace(c.Log.Level)) {
	case "", "debug", "info", "warn", "warning", "error":
	default:
		return fmt.Errorf("log.level %s must be debug, info, warn or error", shown(c.Log.Level))
	}
	switch strings.ToLower(strings.TrimSpace(c.Log.Format)) {
	case "", "json", "text":
	default:
		return fmt.Errorf("log.format %s must be json or text", shown(c.Log.Format))
	}
	return nil
}

// ValidateDestination checks the destination block alone, retention included, and nothing about
// the source. `gitdr doctor -only destination` checks a bucket with it, so a config written before
// any source is connected loads there; every other command calls Validate, which checks both.
func (c *Config) ValidateDestination() error {
	switch c.Destination.Type {
	case "s3":
		if strings.TrimSpace(c.Destination.S3.Bucket) == "" {
			return fmt.Errorf("destination.s3.bucket is required")
		}
		for name, v := range map[string]int64{
			"multipartThreshold": c.Destination.S3.MultipartThreshold,
			"partSize":           c.Destination.S3.PartSize,
		} {
			if v != 0 && (v < minS3PartSize || v > maxS3PartSize) {
				return fmt.Errorf("destination.s3.%s %d must be 0 or between %d (5 MiB) and %d (5 GiB) bytes",
					name, v, int64(minS3PartSize), int64(maxS3PartSize))
			}
		}
	case "gcs":
		if strings.TrimSpace(c.Destination.GCS.Bucket) == "" {
			return fmt.Errorf("destination.gcs.bucket is required")
		}
	case "azure":
		if strings.TrimSpace(c.Destination.Azure.Container) == "" {
			return fmt.Errorf("destination.azure.container is required")
		}
		// The account becomes the blob endpoint's host, <account>.blob.core.windows.net, and the
		// credential goes to that host. The value is not quoted back: a connection string pasted
		// into the wrong field would be.
		if a := c.Destination.Azure.Account; a != "" && !azureAccount.MatchString(a) {
			return errors.New("destination.azure.account must be a storage account name: 3 to 24 lowercase letters and digits")
		}
	default:
		return fmt.Errorf("destination.type %s unsupported (s3 | gcs | azure)", shown(c.Destination.Type))
	}
	switch strings.ToUpper(strings.TrimSpace(c.Destination.Retention.Mode)) {
	case "COMPLIANCE", "GOVERNANCE":
	default:
		return fmt.Errorf("destination.retention.mode %s must be COMPLIANCE or GOVERNANCE", shown(c.Destination.Retention.Mode))
	}
	if c.Destination.Retention.Days <= 0 {
		return fmt.Errorf("destination.retention.days must be > 0 (got %d)", c.Destination.Retention.Days)
	}
	if c.Source.GitHub.MaxRateLimitWait < 0 {
		return fmt.Errorf("source.github.maxRateLimitWait must not be negative (got %s)", c.Source.GitHub.MaxRateLimitWait)
	}
	return nil
}

// The two ways a GitHub run is refused before it starts. Both name source.github.tokenPath, as
// every error about the token file does.
const (
	errGitHubBothCredentials = "source.github: both a token file (source.github.tokenPath) and an App private key " +
		"(GITDR_GITHUB_APP_PRIVATE_KEY or source.github.privateKeyPath) are set; set exactly one"
	errGitHubNoCredential = "no GitHub App private key: set GITDR_GITHUB_APP_PRIVATE_KEY or source.github.privateKeyPath, " +
		"or set source.github.tokenPath to a file holding an installation token"
)

// GitHubTokenFile says which credential a GitHub run uses: the token file's path when
// source.github.tokenPath is set, and "" when an App private key is. Both, or neither, is an
// error.
//
// Both is refused rather than resolved by precedence. The token file exists so that a run never
// holds the App key, which can mint a token for every installation of the App; a run handed both
// would hold it anyway, and quietly preferring one would hide that.
//
// It reads nothing, and nothing Validate does touches the file either, so verify, restore and
// drill run without it. With a token file, appID and installationID are ignored rather than
// refused: the token already belongs to one installation.
func (c *Config) GitHubTokenFile() (string, error) {
	tokenPath := strings.TrimSpace(c.Source.GitHub.TokenPath)
	appKey := strings.TrimSpace(c.Source.GitHub.PrivateKey.Reveal()) != "" ||
		strings.TrimSpace(c.Source.GitHub.PrivateKeyPath) != ""
	switch {
	case tokenPath != "" && appKey:
		return "", errors.New(errGitHubBothCredentials)
	case tokenPath != "":
		return tokenPath, nil
	case appKey:
		return "", nil
	default:
		return "", errors.New(errGitHubNoCredential)
	}
}

// ResolveGitHubPrivateKey returns the GitHub App private key PEM from env (preferred)
// or the configured file path.
func (c *Config) ResolveGitHubPrivateKey() ([]byte, error) {
	if !c.Source.GitHub.PrivateKey.IsZero() {
		return []byte(c.Source.GitHub.PrivateKey.Reveal()), nil
	}
	if p := strings.TrimSpace(c.Source.GitHub.PrivateKeyPath); p != "" {
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("read github app private key: %w", err)
		}
		return b, nil
	}
	return nil, errors.New(errGitHubNoCredential)
}

// ResolveManifestSigningKey returns the manifest signing key from env (preferred) or
// the configured file path.
func (c *Config) ResolveManifestSigningKey() ([]byte, error) {
	if !c.Manifest.SigningKey.IsZero() {
		return []byte(c.Manifest.SigningKey.Reveal()), nil
	}
	if p := strings.TrimSpace(c.Manifest.SigningKeyPath); p != "" {
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("read manifest signing key: %w", err)
		}
		return b, nil
	}
	return nil, fmt.Errorf("no manifest signing key: set GITDR_MANIFEST_SIGNING_KEY or manifest.signingKeyPath")
}

// EncryptionKeyMaterial returns the raw encryption key material (from env) when
// encryption is enabled, or nil when disabled. The crypto package parses/validates it.
func (c *Config) EncryptionKeyMaterial() ([]byte, error) {
	if !c.Encryption.Enabled {
		return nil, nil
	}
	if c.Encryption.Key.IsZero() {
		return nil, fmt.Errorf("encryption enabled but GITDR_ENCRYPTION_KEY is not set")
	}
	return []byte(c.Encryption.Key.Reveal()), nil
}

// ResolveManifestPublicKey returns the manifest public key from the configured path.
func (c *Config) ResolveManifestPublicKey() ([]byte, error) {
	if p := strings.TrimSpace(c.Manifest.PublicKeyPath); p != "" {
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("read manifest public key: %w", err)
		}
		return b, nil
	}
	return nil, fmt.Errorf("no manifest public key: set manifest.publicKeyPath")
}

// SplitList splits a comma-separated list, trims the spaces around each item and drops the empty
// ones, so "a, b," is a and b. A list setting reads its environment variable with it, and the
// command line flag that sets it does the same, so the two cannot read one value differently.
func SplitList(s string) []string {
	var out []string
	for _, item := range strings.Split(s, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}
