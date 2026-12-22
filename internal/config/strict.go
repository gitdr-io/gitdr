package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// A setting that cannot be read stops the run. Somebody who asks for worm.require with a value or a
// key gitdr cannot read would otherwise get a run without it, and nothing would say so.

// quotable is the longest value or key an error repeats. Every credential gitdr takes is longer,
// and one does get pasted into the setting beside its own.
const quotable = 19

// shown is a value as an error repeats it: quoted, or only its length when it is long enough to be a
// credential.
func shown(v string) string {
	if len(v) > quotable {
		return fmt.Sprintf("<%d characters>", len(v))
	}
	return strconv.Quote(v)
}

// settingName is what a key has to look like for an error to repeat it. A colon with no space after
// it makes a secret part of the key, as in `{ token:glpat-... }`.
var settingName = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// secretKeys are the keys a secret would have in the config file, and the variable that takes it.
var secretKeys = map[string]string{
	"source.github.privateKey":           envPrefix + "GITHUB_APP_PRIVATE_KEY",
	"source.gitlab.token":                envPrefix + "GITLAB_TOKEN",
	"destination.azure.connectionString": envPrefix + "DESTINATION_AZURE_CONNECTIONSTRING",
	"manifest.signingKey":                envPrefix + "MANIFEST_SIGNING_KEY",
	"encryption.key":                     envPrefix + "ENCRYPTION_KEY",
}

// decodeFile reads the config file into c.
func decodeFile(b []byte, c *Config) error {
	dec := yaml.NewDecoder(bytes.NewReader(b))
	var doc yaml.Node
	if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
		return nil // nothing in it
	} else if err != nil {
		return err
	}
	for {
		var more yaml.Node
		if err := dec.Decode(&more); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return err
		}
		if root := more.Content[0]; root.ShortTag() != "!!null" {
			return fmt.Errorf("line %d: a second YAML document starts here, and gitdr reads only one", root.Line)
		}
	}
	err := doc.Decode(c)
	var typeErr *yaml.TypeError
	if err != nil && !errors.As(err, &typeErr) {
		return err // an anchor that contains itself, say, which misread would follow for ever
	}
	return errors.Join(append([]error{err}, misread(&doc, reflect.TypeFor[Config](), "")...)...)
}

// misread is what the decoder passes over in silence in n, which is read into a t: a key that is
// not a setting, a value it would cut short, and a setting with nothing after it.
func misread(n *yaml.Node, t reflect.Type, path string) []error {
	switch {
	case n.Kind == yaml.DocumentNode:
		return misread(n.Content[0], t, path)
	case n.Kind == yaml.AliasNode:
		return misread(n.Alias, t, path)
	case t.Kind() != reflect.Struct:
		return misreadValue(n, t, path)
	case n.Kind != yaml.MappingNode:
		return nil // an empty section, or one the decoder refused
	}
	fields := fieldsOf(t)
	var errs []error
	for i := 0; i+1 < len(n.Content); i += 2 {
		key, value := n.Content[i], n.Content[i+1]
		for key.Kind == yaml.AliasNode {
			key = key.Alias
		}
		if key.ShortTag() == "!!merge" {
			merged := []*yaml.Node{value}
			if value.Kind == yaml.SequenceNode {
				merged = value.Content
			}
			for _, m := range merged {
				errs = append(errs, misread(m, t, path)...)
			}
			continue
		}
		if key.Kind != yaml.ScalarNode {
			continue // the decoder refused it
		}
		at := strings.TrimPrefix(path+"."+key.Value, ".")
		if field, ok := fields[key.Value]; ok {
			errs = append(errs, misread(value, field, at)...)
			continue
		}
		errs = append(errs, fmt.Errorf("line %d: %s", key.Line, notASetting(path, key.Value, slices.Collect(maps.Keys(fields)))))
	}
	return errs
}

// misreadValue is misread for a single setting. A text or a list with nothing after it asks for
// nothing, and is left alone.
func misreadValue(n *yaml.Node, t reflect.Type, path string) []error {
	want := takes(t)
	if want == "" {
		return nil
	}
	var number float64
	switch tag := n.ShortTag(); {
	case tag == "!!null":
		return []error{fmt.Errorf("line %d: %s takes %s, and it is empty", n.Line, path, want)}
	case tag == "!!float" && t != reflect.TypeFor[Size](): // which reads its own value
		if err := n.Decode(&number); err == nil && number != math.Trunc(number) {
			return []error{fmt.Errorf("line %d: %s takes %s, not %s", n.Line, path, want, shown(n.Value))}
		}
	}
	return nil
}

// notASetting says that the section at path has no setting called key, and names what was probably
// meant.
func notASetting(path, key string, names []string) string {
	in := path
	if in != "" {
		in += "."
	}
	if variable, ok := secretKeys[in+key]; ok {
		return fmt.Sprintf("%s is a secret, which the config file never holds; set %s", in+key, variable)
	}
	if len(key) > quotable || !settingName.MatchString(key) {
		return fmt.Sprintf("%s<%d characters> is not a setting", in, len(key))
	}
	if near := nearest(key, names); near != "" {
		return fmt.Sprintf("%s is not a setting, did you mean %s?", in+key, in+near)
	}
	return in + key + " is not a setting"
}

// fieldsOf is the settings of a section, by the name each has in the config file.
func fieldsOf(t reflect.Type) map[string]reflect.Type {
	fields := make(map[string]reflect.Type, t.NumField())
	for f := range t.Fields() {
		if name := f.Tag.Get("yaml"); name != "-" {
			fields[name] = f.Type
		}
	}
	return fields
}

// takes is what a setting of this type takes, in words, or "" for a text or a list of them.
func takes(t reflect.Type) string {
	switch {
	case t == reflect.TypeFor[time.Duration]():
		return "a duration such as 90m"
	case t == reflect.TypeFor[Size]():
		return "a size such as 20GiB"
	case t.Kind() == reflect.Bool:
		return "true or false"
	case t.Kind() == reflect.Int || t.Kind() == reflect.Int64:
		return "a whole number"
	}
	return ""
}

// nearest is the one of names that s is one or two letters away from, whatever the case, or "" when
// none is. A name as short as the difference is not near, it is another word.
func nearest(s string, names []string) string {
	best, found := min(3, len(s)), ""
	for _, name := range slices.Sorted(slices.Values(names)) {
		if d := distance(strings.ToLower(s), strings.ToLower(name)); d < best {
			best, found = d, name
		}
	}
	return found
}

// distance is how many letters have to be added, removed or changed to turn a into b.
func distance(a, b string) int {
	row := make([]int, len(b)+1)
	for j := range row {
		row[j] = j
	}
	for i := range len(a) {
		diagonal := row[0]
		row[0] = i + 1
		for j := range len(b) {
			change := diagonal
			if a[i] != b[j] {
				change++
			}
			diagonal = row[j+1]
			row[j+1] = min(change, row[j]+1, row[j+1]+1)
		}
	}
	return row[len(b)]
}
