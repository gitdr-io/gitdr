package config

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// loadDoc loads a config file that holds doc.
func loadDoc(t *testing.T, doc string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gitdr.yaml")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(path)
}

// A variable whose value cannot be read stops the run and says what it takes. It used to be
// dropped, so GITDR_WORM_REQUIRE=yes ran without the guarantee it asked for, and nothing said so.
func TestAVariableThatCannotBeReadIsAnError(t *testing.T) {
	const (
		yesOrNo  = "true or false"
		number   = "a whole number"
		duration = "a duration such as 90m"
		size     = "a size such as 20GiB"
	)
	for _, tc := range []struct{ name, value, takes string }{
		{"GITDR_WORM_REQUIRE", "yes", yesOrNo},
		{"GITDR_ENCRYPTION_ENABLED", "on", yesOrNo},
		{"GITDR_BACKUP_RESUME", "no", yesOrNo},
		{"GITDR_BACKUP_LFS", "enabled", yesOrNo},
		{"GITDR_DESTINATION_S3_USEPATHSTYLE", "2", yesOrNo},
		{"GITDR_DESTINATION_RETENTION_DAYS", "30d", number},
		{"GITDR_BACKUP_CONCURRENCY", "4.5", number},
		{"GITDR_SOURCE_GITHUB_APPID", "app-7", number},
		{"GITDR_SOURCE_GITHUB_INSTALLATIONID", "1,000", number},
		{"GITDR_DESTINATION_S3_MULTIPARTTHRESHOLD", "8MiB", number},
		{"GITDR_DESTINATION_S3_PARTSIZE", "9999999999999999999", number},
		{"GITDR_SOURCE_GITHUB_MAXRATELIMITWAIT", "90", duration},
		{"GITDR_BACKUP_MAXREPOSIZE", "20GB", size},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(tc.name, tc.value)
			c, err := Load("")
			want := tc.name + " takes " + tc.takes + `, not "` + tc.value + `"`
			if err == nil || err.Error() != want {
				t.Errorf("Load with %s=%s: err = %v, want %q", tc.name, tc.value, err, want)
			}
			if c != nil {
				t.Error("a config came back beside the error")
			}

			// Set and empty is what a template leaves when its own variable is missing.
			t.Setenv(tc.name, "")
			want = tc.name + " takes " + tc.takes + ", and it is empty"
			if _, err := Load(""); err == nil || err.Error() != want {
				t.Errorf("Load with %s empty: err = %v, want %q", tc.name, err, want)
			}
		})
	}
}

// Every variable that cannot be read is named at once, so one edit fixes them all.
func TestEveryUnreadableVariableIsNamedAtOnce(t *testing.T) {
	t.Setenv("GITDR_WORM_REQUIRE", "yes")
	t.Setenv("GITDR_DESTINATION_RETENTION_DAYS", "thirty")
	_, err := Load("")
	if err == nil {
		t.Fatal("no error")
	}
	for _, name := range []string{"GITDR_WORM_REQUIRE", "GITDR_DESTINATION_RETENTION_DAYS"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("the error does not name %s: %v", name, err)
		}
	}
}

// A secret can land in the variable beside its own. The error counts what it found there and never
// prints it: no credential gitdr takes is as short as the values it does quote.
func TestAnUnreadableVariableNeverPrintsASecret(t *testing.T) {
	for name, secret := range map[string]string{
		"GITDR_ENCRYPTION_ENABLED":          "0123456789abcdef0123456789abcdef",
		"GITDR_SOURCE_GITHUB_APPID":         "-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA\n-----END RSA PRIVATE KEY-----",
		"GITDR_DESTINATION_S3_USEPATHSTYLE": "glpat-0123456789abcdefghij",
	} {
		t.Setenv(name, secret)
		_, err := Load("")
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: err = %v, want it named", name, err)
			continue
		}
		for i := 0; i+8 <= len(secret); i++ {
			if strings.Contains(err.Error(), secret[i:i+8]) {
				t.Errorf("%s: the error prints part of the value: %v", name, err)
				break
			}
		}
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
}

// A key gitdr does not know is an error that says where it is and what it was probably meant to be.
// It used to be ignored, so `requrei: true` ran without the guarantee it asked for.
func TestAnUnknownKeyIsAnError(t *testing.T) {
	for _, tc := range []struct{ name, doc, want string }{
		{"two letters swapped", "worm:\n  requrei: true\n",
			"line 2: worm.requrei is not a setting, did you mean worm.require?"},
		{"a letter too many", "log:\n  level: info\ndestination:\n  retention:\n    dayss: 90\n",
			"line 5: destination.retention.dayss is not a setting, did you mean destination.retention.days?"},
		{"another case", "source:\n  baseurl: https://ghe.example.com/api/v3\n",
			"line 2: source.baseurl is not a setting, did you mean source.baseURL?"},
		{"a whole section", "Worm:\n  require: true\n",
			"line 1: Worm is not a setting, did you mean worm?"},
		{"nothing close", "destination:\n  s3:\n    kmsKey: alias/backups\n",
			"line 3: destination.s3.kmsKey is not a setting"},
		{"a key one level too high", "worm:\nrequire: true\n",
			"line 2: require is not a setting"},
		{"in flow style", "destination: { s3: { bucket: b, regoin: us-east-1 } }\n",
			"line 1: destination.s3.regoin is not a setting, did you mean destination.s3.region?"},
		{"through an anchor", "destination:\n  s3: &store\n    bukcet: b\n  gcs: *store\n",
			"line 3: destination.s3.bukcet is not a setting, did you mean destination.s3.bucket?\n" +
				"line 3: destination.gcs.bukcet is not a setting, did you mean destination.gcs.bucket?"},
		{"merged in", "destination:\n  s3:\n    <<: { bucket: b, usePathStlye: true }\n    region: us-east-1\n",
			"line 3: destination.s3.usePathStlye is not a setting, did you mean destination.s3.usePathStyle?"},
		{"merged in from a list", "destination:\n  s3:\n    <<: [{ bucket: b }, { regionn: x }]\n",
			"line 3: destination.s3.regionn is not a setting, did you mean destination.s3.region?"},
		{"two at once", "worm:\n  requrei: true\nlog:\n  lvel: debug\n",
			"line 2: worm.requrei is not a setting, did you mean worm.require?\n" +
				"line 4: log.lvel is not a setting, did you mean log.level?"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := loadDoc(t, tc.doc)
			if err == nil {
				t.Fatalf("loaded: %+v", c)
			}
			if _, got, _ := strings.Cut(err.Error(), `gitdr.yaml": `); got != tc.want {
				t.Errorf("err = %v\nwant it to end in %q", err, tc.want)
			}
		})
	}
}

// The decoder drops a null key without a word, whatever it was meant to be.
func TestANullKeyIsAnError(t *testing.T) {
	if c, err := loadDoc(t, "worm:\n  ~: true\n"); err == nil {
		t.Errorf("loaded: %+v", c.WORM)
	}
}

// Anchors and merges still work when every key in them is a setting.
func TestAnchorsOfKnownKeysStillLoad(t *testing.T) {
	c, err := loadDoc(t, "destination:\n  s3: &store\n    bucket: b\n    endpoint: https://s3.example.com\n  gcs:\n    <<: *store\n    bucket: c\n")
	if err != nil {
		t.Fatal(err)
	}
	if c.Destination.GCS.Bucket != "c" || c.Destination.GCS.Endpoint != "https://s3.example.com" {
		t.Errorf("gcs = %+v", c.Destination.GCS)
	}
}

// A value the YAML decoder bends or drops without a word is an error too: a fraction it cuts to a
// whole number, and a setting with nothing after it, which is what a template leaves when its own
// variable is missing. A section or a text with nothing after it asks for nothing and still loads.
func TestAValueTheDecoderWouldBendIsAnError(t *testing.T) {
	for _, tc := range []struct{ name, doc, want string }{
		{"a fraction", "destination:\n  retention:\n    days: 1.9\n",
			`line 3: destination.retention.days takes a whole number, not "1.9"`},
		{"nothing after a yes or no", "worm:\n  require:\n",
			"line 2: worm.require takes true or false, and it is empty"},
		{"nothing after a number", "backup:\n  concurrency: ~\n",
			"line 2: backup.concurrency takes a whole number, and it is empty"},
		{"nothing after a duration", "source:\n  github:\n    maxRateLimitWait:\n",
			"line 3: source.github.maxRateLimitWait takes a duration such as 90m, and it is empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := loadDoc(t, tc.doc)
			if err == nil {
				t.Fatalf("loaded: %+v", c)
			}
			if _, got, _ := strings.Cut(err.Error(), `gitdr.yaml": `); got != tc.want {
				t.Errorf("err = %v\nwant it to end in %q", err, tc.want)
			}
		})
	}

	c, err := loadDoc(t, "destination:\n  gcs:\n  s3:\n    endpoint:\n    bucket: b\n  retention:\n    days: 1e2\nsource:\n  include:\nworm:\n  require: yes\n")
	if err != nil {
		t.Fatalf("a config that asks for nothing odd was refused: %v", err)
	}
	if c.Destination.Retention.Days != 100 || !c.WORM.Require || c.Destination.S3.Bucket != "b" {
		t.Errorf("config = %+v", c)
	}
}

// gitdr reads one YAML document. A second one was ignored, with whatever it asked for.
func TestASecondDocumentIsAnError(t *testing.T) {
	for _, doc := range []string{
		"log:\n  level: warn\n---\nworm:\n  require: true\n",
		"log:\n  level: warn\n...\nworm: [\n",
	} {
		if _, err := loadDoc(t, doc); err == nil {
			t.Errorf("%q loaded", doc)
		}
	}
	for _, doc := range []string{"", "# nothing set\n", "---\nlog:\n  level: warn\n", "log:\n  level: warn\n---\n"} {
		if _, err := loadDoc(t, doc); err != nil {
			t.Errorf("%q refused: %v", doc, err)
		}
	}
}

// Secrets never come from the config file, so one written there was ignored and the run failed
// later for want of it. The error now names the variable that takes it, and never the value.
func TestASecretInTheFileNamesItsVariable(t *testing.T) {
	const secret = "canary-2f61c0de"
	for _, tc := range []struct{ doc, key, variable string }{
		{"source:\n  gitlab:\n    token: " + secret + "\n", "source.gitlab.token", "GITDR_GITLAB_TOKEN"},
		{"source:\n  github:\n    privateKey: " + secret + "\n", "source.github.privateKey", "GITDR_GITHUB_APP_PRIVATE_KEY"},
		{"destination:\n  azure:\n    connectionString: " + secret + "\n", "destination.azure.connectionString", "GITDR_DESTINATION_AZURE_CONNECTIONSTRING"},
		{"manifest:\n  signingKey: " + secret + "\n", "manifest.signingKey", "GITDR_MANIFEST_SIGNING_KEY"},
		{"encryption:\n  key: " + secret + "\n", "encryption.key", "GITDR_ENCRYPTION_KEY"},
	} {
		_, err := loadDoc(t, tc.doc)
		if err == nil {
			t.Errorf("%s in the file loaded", tc.key)
			continue
		}
		if !strings.Contains(err.Error(), tc.key+" is a secret") || !strings.Contains(err.Error(), tc.variable) {
			t.Errorf("err = %v, want %s called a secret and %s named", err, tc.key, tc.variable)
		}
		if strings.Contains(err.Error(), "canary") {
			t.Errorf("the error prints the value: %v", err)
		}
	}

	// A colon forgotten in flow style makes the secret itself the key.
	_, err := loadDoc(t, "source:\n  gitlab: { token glpat-"+secret+" }\n")
	if err == nil || strings.Contains(err.Error(), "canary") {
		t.Errorf("err = %v, want an error that does not print the key", err)
	}
}

// config.example.yaml says every field can be set from the environment. These two could not.
func TestIncludeAndExcludeFromTheEnvironment(t *testing.T) {
	t.Setenv("GITDR_SOURCE_INCLUDE", "acme/*, beta/api")
	t.Setenv("GITDR_SOURCE_EXCLUDE", "acme/scratch")
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"acme/*", "beta/api"}; !slices.Equal(c.Source.Include, want) {
		t.Errorf("source.include = %q, want %q", c.Source.Include, want)
	}
	if want := []string{"acme/scratch"}; !slices.Equal(c.Source.Exclude, want) {
		t.Errorf("source.exclude = %q, want %q", c.Source.Exclude, want)
	}
}

// The settings that take one of a few words are checked after everything is read, and hold to the
// same rule: a word is repeated, and what is long enough to be a credential is only counted.
func TestAWrongWordNeverPrintsASecret(t *testing.T) {
	const secret = "glpat-0123456789abcdefghij"
	for name, set := range map[string]func(*Config, string){
		"source.type":                func(c *Config, v string) { c.Source.Type = v },
		"destination.type":           func(c *Config, v string) { c.Destination.Type = v },
		"destination.retention.mode": func(c *Config, v string) { c.Destination.Retention.Mode = v },
		"log.level":                  func(c *Config, v string) { c.Log.Level = v },
		"log.format":                 func(c *Config, v string) { c.Log.Format = v },
	} {
		for v, want := range map[string]string{"nonsense": name + ` "nonsense"`, secret: name + " <26 characters>"} {
			c := Default()
			c.Destination.S3.Bucket = "b"
			set(c, v)
			err := errors.Join(c.Validate(), c.ValidateLog())
			if err == nil || !strings.HasPrefix(err.Error(), want) {
				t.Errorf("err = %v, want it to start with %q", err, want)
			}
		}
	}
}

// A pattern that is not one matches nothing, so the repositories it was meant to include were left
// out of every backup, and the ones it was meant to exclude were copied.
func TestAMalformedPatternIsRefused(t *testing.T) {
	for _, set := range []func(*Config){
		func(c *Config) { c.Source.Include = []string{"acme/*", "beta/[api"} },
		func(c *Config) { c.Source.Exclude = []string{"beta/[api"} },
	} {
		c := Default()
		c.Destination.S3.Bucket = "b"
		if err := c.Validate(); err != nil {
			t.Fatal(err)
		}
		set(c)
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), `"beta/[api"`) {
			t.Errorf("Validate = %v, want the pattern named", err)
		}
	}
}
