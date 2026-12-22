package cli

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A run says once, as it starts, which variables in its environment git no longer gets, by name
// and never by value: GIT_CONFIG_PARAMETERS can carry a credential.
func TestLoadNamesTheVariablesGitNoLongerGets(t *testing.T) {
	const secret = "Y2FuYXJ5LWluLWEtdmFsdWU"
	t.Setenv("GITDR_LOG_LEVEL", "info")
	t.Setenv("GIT_CONFIG_PARAMETERS", "'http.extraheader'='Authorization: Basic "+secret+"'")

	var err error
	logs := captureStderr(t, func() { _, _, err = (&commonOpts{}).load() })
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(logs, withheldWarning); n != 1 {
		t.Fatalf("the warning is logged %d times, want once:\n%s", n, logs)
	}
	if !strings.Contains(logs, "GIT_CONFIG_PARAMETERS") {
		t.Errorf("the warning does not name GIT_CONFIG_PARAMETERS:\n%s", logs)
	}
	if strings.Contains(logs, secret) {
		t.Errorf("the warning printed a value:\n%s", logs)
	}
}

// A setting that cannot be read stops every command before it does anything, with the exit code a
// bad config has always had. Before, the run went on without the guarantee the setting asked for.
func TestASettingThatCannotBeReadStopsEveryCommand(t *testing.T) {
	file := filepath.Join(t.TempDir(), "gitdr.yaml")
	if err := os.WriteFile(file, []byte("destination:\n  s3:\n    bucket: b\nworm:\n  requrei: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"backup"},
		{"restore", "-repo", "acme/api", "-manifest", "k", "-out", filepath.Join(t.TempDir(), "out")},
		{"verify", "-manifest", "k"},
		{"drill", "-manifest", "k"},
		{"doctor"},
	} {
		t.Run(args[0], func(t *testing.T) {
			var code int
			logs := captureStderr(t, func() { code = Run(context.Background(), append(slices.Clone(args), "-config", file)) })
			if want := "line 5: worm.requrei is not a setting, did you mean worm.require?"; code != 1 || !strings.Contains(logs, want) {
				t.Errorf("exit %d, want 1 and %q:\n%s", code, want, logs)
			}

			t.Setenv("GITDR_WORM_REQUIRE", "yes")
			logs = captureStderr(t, func() { code = Run(context.Background(), args) })
			if want := `config: GITDR_WORM_REQUIRE takes true or false, not "yes"`; code != 1 || !strings.Contains(logs, want) {
				t.Errorf("exit %d, want 1 and %q:\n%s", code, want, logs)
			}
		})
	}
}

// The flags reach the log settings too, and one that names no level is refused like the others.
func TestAnUnknownLogLevelIsRefused(t *testing.T) {
	const want = `log.level "verbose" must be debug, info, warn or error`
	if _, _, err := (&commonOpts{logLevel: "verbose"}).load(); err == nil || err.Error() != want {
		t.Errorf("--log-level verbose: err = %v, want %q", err, want)
	}
	t.Setenv("GITDR_LOG_LEVEL", "verbose")
	if _, _, err := (&commonOpts{}).load(); err == nil || err.Error() != want {
		t.Errorf("GITDR_LOG_LEVEL=verbose: err = %v, want %q", err, want)
	}
}

// A GITDR_ variable gitdr does not read is a warning, by name and never by value, since another
// tool may use the same prefix. The names gitdr reads are not in it.
func TestLoadNamesTheVariablesItDoesNotKnow(t *testing.T) {
	const value = "canary-9b1d"
	t.Setenv("GITDR_WORM_REQUIRED", value)
	t.Setenv("GITDR_WORM_REQUIRE", "false")

	var err error
	logs := captureStderr(t, func() { _, _, err = (&commonOpts{}).load() })
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(logs, unknownWarning); n != 1 {
		t.Fatalf("the warning is logged %d times, want once:\n%s", n, logs)
	}
	if !strings.Contains(logs, `"GITDR_WORM_REQUIRED, did you mean GITDR_WORM_REQUIRE?"`) {
		t.Errorf("the warning does not name the variable and the one it was meant to be:\n%s", logs)
	}
	if strings.Contains(logs, value) {
		t.Errorf("the warning printed a value:\n%s", logs)
	}

	if err := os.Unsetenv("GITDR_WORM_REQUIRED"); err != nil {
		t.Fatal(err)
	}
	if logs := captureStderr(t, func() { _, _, _ = (&commonOpts{}).load() }); strings.Contains(logs, unknownWarning) {
		t.Errorf("warned with nothing unknown set:\n%s", logs)
	}
}
