package config

import (
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"gitdr.io/gitdr/internal/redact"
)

// repoFiles is every file of the repository whose name has one of these endings, by its path from
// the root. Directories that start with a dot hold no samples.
func repoFiles(t *testing.T, endings ...string) map[string][]byte {
	t.Helper()
	root := filepath.Join("..", "..")
	files := map[string][]byte{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && path != root && strings.HasPrefix(d.Name(), "."):
			return filepath.SkipDir
		case d.IsDir() || !slices.ContainsFunc(endings, func(e string) bool { return strings.HasSuffix(path, e) }):
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		name, err := filepath.Rel(root, path)
		files[filepath.ToSlash(name)] = b
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

var yamlBlock = regexp.MustCompile("(?ms)^```ya?ml\n(.*?)^```")

// Every config the repository shows somebody loads: the example, the chart's default, what deploy/
// holds, and each YAML block in a document. They are read from the files, so one that goes stale
// fails here and not on the first person who copies it. A YAML block that is not a gitdr config
// would fail too, and should say what it is after the word yaml.
func TestEverySampleConfigLoads(t *testing.T) {
	samples := map[string][]byte{}
	for name, b := range repoFiles(t, ".yaml", ".yml") {
		if name == "config.example.yaml" || strings.HasPrefix(name, "deploy/") {
			samples[name] = b
		}
	}
	for name, b := range repoFiles(t, "charts/gitdr/values.yaml") {
		var values struct {
			Config yaml.Node `yaml:"config"`
		}
		if err := yaml.Unmarshal(b, &values); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		block, err := yaml.Marshal(&values.Config)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		samples[name] = block
	}
	for name, b := range repoFiles(t, ".md") {
		for _, block := range yamlBlock.FindAllSubmatch(b, -1) {
			samples[name] = append(samples[name], block[1]...)
		}
	}
	for _, name := range []string{"config.example.yaml", "charts/gitdr/values.yaml", "docs/QUICKSTART.md"} {
		if len(samples[name]) == 0 {
			t.Errorf("no config found in %s", name)
		}
	}
	for name, doc := range samples {
		t.Run(name, func(t *testing.T) {
			c, err := loadDoc(t, string(doc))
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Validate(); err != nil {
				t.Error(err)
			}
			if err := c.ValidateLog(); err != nil {
				t.Error(err)
			}
		})
	}
}

// Every GITDR_ variable the repository tells somebody to set is one gitdr reads, in the documents,
// the chart, the samples and the code itself. One it does not read would only be warned about.
func TestEveryVariableTheRepositoryNamesIsKnown(t *testing.T) {
	known := knownVariables()
	named := regexp.MustCompile(`GITDR_[A-Z0-9_]+`)
	found := map[string]bool{}
	for name, b := range repoFiles(t, ".md", ".yaml", ".yml", ".tpl", ".txt", ".sh", ".cron", ".service", ".go", "Makefile", "Dockerfile") {
		if strings.HasSuffix(name, "_test.go") {
			continue // these name variables that do not exist, to see them refused
		}
		for _, v := range named.FindAllString(string(b), -1) {
			found[v] = true
			if !slices.Contains(known, v) && !strings.HasPrefix(v, "GITDR_TEST_") {
				t.Errorf("%s names %s, which gitdr does not read", name, v)
			}
		}
	}
	for _, v := range []string{"GITDR_DEADLINE", "GITDR_CONFIG", "GITDR_ENCRYPTION_KEY"} {
		if !found[v] {
			t.Errorf("%s was not found anywhere, so this test does not read what it should", v)
		}
	}
}

// config.example.yaml says every field has a variable named after its path. A secret has no field
// in the file, and is listed with its variable in secretKeys instead.
func TestEveryFieldHasAVariable(t *testing.T) {
	known := knownVariables()
	secrets := 0
	var walk func(reflect.Type, string)
	walk = func(typ reflect.Type, path string) {
		for i := range typ.NumField() {
			f := typ.Field(i)
			name := f.Tag.Get("yaml")
			if f.Type == reflect.TypeFor[redact.Secret]() {
				secrets++
				if name != "-" {
					t.Errorf("%s%s is a secret the config file can set", path, f.Name)
				}
				at := path + strings.ToLower(f.Name[:1]) + f.Name[1:]
				if v := secretKeys[at]; !slices.Contains(known, v) {
					t.Errorf("secretKeys has no variable gitdr reads for %s (%q)", at, v)
				}
				continue
			}
			if name == "" || name == "-" {
				t.Errorf("%s%s has no name in the config file", path, f.Name)
				continue
			}
			if f.Type.Kind() == reflect.Struct {
				walk(f.Type, path+name+".")
				continue
			}
			if v := envPrefix + strings.ToUpper(strings.ReplaceAll(path+name, ".", "_")); !slices.Contains(known, v) {
				t.Errorf("%s%s has no variable %s", path, name, v)
			}
		}
	}
	walk(reflect.TypeFor[Config](), "")
	if secrets != len(secretKeys) {
		t.Errorf("the config holds %d secrets and secretKeys names %d", secrets, len(secretKeys))
	}
}

// A GITDR_ variable gitdr does not read is named, with the one it was probably meant to be. The
// ones it does read, and the ones its own tests use, are not.
func TestUnknownVariables(t *testing.T) {
	for _, name := range knownVariables() {
		t.Setenv(name, "x")
	}
	t.Setenv("GITDR_TEST_S3_ENDPOINT", "http://127.0.0.1:9000")
	t.Setenv("GITDRIVE_HOME", "/srv")
	if got := UnknownVariables(); len(got) != 0 {
		t.Errorf("unknown = %q, want none", got)
	}

	t.Setenv("GITDR_WORM_REQUIRED", "a-value")
	t.Setenv("GITDR_DESTINATION_S3_BUKCET", "a-value")
	t.Setenv("GITDR_AGENT_HOME", "a-value")
	want := []string{
		"GITDR_AGENT_HOME",
		"GITDR_DESTINATION_S3_BUKCET, did you mean GITDR_DESTINATION_S3_BUCKET?",
		"GITDR_WORM_REQUIRED, did you mean GITDR_WORM_REQUIRE?",
	}
	if got := UnknownVariables(); !slices.Equal(got, want) {
		t.Errorf("unknown = %q\nwant %q", got, want)
	}
}

// The log is built with what log.level and log.format say, so a word it does not have fell back to
// info, or to JSON, without a word.
func TestValidateLog(t *testing.T) {
	for _, tc := range []struct {
		level, format string
		wantErr       string
	}{
		{"info", "json", ""},
		{"", "", ""},
		{"DEBUG", "Text", ""},
		{"warning", "json", ""},
		{"verbose", "json", `log.level "verbose" must be debug, info, warn or error`},
		{"info", "logfmt", `log.format "logfmt" must be json or text`},
	} {
		c := Default()
		c.Log = LogConfig{Level: tc.level, Format: tc.format}
		err := c.ValidateLog()
		if got := errText(err); got != tc.wantErr {
			t.Errorf("level %q, format %q: err = %q, want %q", tc.level, tc.format, got, tc.wantErr)
		}
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
