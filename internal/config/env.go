package config

import (
	"fmt"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"gitdr.io/gitdr/internal/redact"
)

const envPrefix = "GITDR_"

// envReader reads the GITDR_ variables into a config. It keeps the name of each one it looks for,
// which is what makes any other unknown, and an error for each value it cannot read.
type envReader struct {
	lookup func(string) (string, bool)
	names  []string
	errs   []error
}

func (r *envReader) get(key string) (value string, ok bool) {
	r.names = append(r.names, envPrefix+key)
	return r.lookup(envPrefix + key)
}

func (r *envReader) text(dst *string, key string) {
	if v, ok := r.get(key); ok {
		*dst = v
	}
}

// secret reads a secret and takes it out of the environment, so that a process gitdr starts
// without choosing its environment, as the cloud SDKs start an AWS credential_process or the Azure
// CLI, does not inherit it. git never could (gitexec's passedThrough). /proc/<pid>/environ still
// holds it, since that is the environment gitdr started with; what closes that to other processes
// is that gitdr is not dumpable (cmd/gitdr).
func (r *envReader) secret(dst *redact.Secret, key string) {
	if v, ok := r.get(key); ok {
		*dst = redact.Secret(v)
		_ = os.Unsetenv(envPrefix + key)
	}
}

// list reads a comma-separated list (SplitList). Set and empty is an empty list, as it is an empty
// string for text.
func (r *envReader) list(dst *[]string, key string) {
	if v, ok := r.get(key); ok {
		*dst = SplitList(v)
	}
}

// envValue reads a variable that has to parse. An empty one does not: it is what a template leaves
// when its own variable is missing.
func envValue[T any](r *envReader, dst *T, key string, parse func(string) (T, error)) {
	v, ok := r.get(key)
	if !ok {
		return
	}
	v = strings.TrimSpace(v)
	parsed, err := parse(v)
	if err == nil {
		*dst = parsed
		return
	}
	found := "not " + shown(v)
	if v == "" {
		found = "and it is empty"
	}
	r.errs = append(r.errs, fmt.Errorf("%s%s takes %s, %s", envPrefix, key, takes(reflect.TypeFor[T]()), found))
}

func parseInt64(s string) (int64, error) { return strconv.ParseInt(s, 10, 64) }

// knownVariables is every GITDR_ variable gitdr reads.
func knownVariables() []string {
	r := envReader{lookup: func(string) (string, bool) { return "", false }}
	r.readInto(Default())
	return append(r.names, envPrefix+"CONFIG", envPrefix+"DEADLINE") // these two the command line reads
}

// UnknownVariables is the GITDR_ variables in the environment that gitdr does not read, each with
// the one it was probably meant to be. It is for a warning and not an error, because another tool
// may use the same prefix. GITDR_TEST_ belongs to gitdr's own tests.
func UnknownVariables() []string {
	known := knownVariables()
	var unknown []string
	for _, v := range os.Environ() {
		name, _, _ := strings.Cut(v, "=")
		if !strings.HasPrefix(name, envPrefix) || strings.HasPrefix(name, envPrefix+"TEST_") || slices.Contains(known, name) {
			continue
		}
		if near := nearest(name, known); near != "" {
			name += ", did you mean " + near + "?"
		}
		unknown = append(unknown, name)
	}
	slices.Sort(unknown)
	return unknown
}
