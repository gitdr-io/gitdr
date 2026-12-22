package config

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Size is a number of bytes, written with its unit: 20GiB.
type Size int64

// sizeUnits is the units a size takes, the largest first. A GB is left out, because it is 10^9 bytes
// to one person and 2^30 to the next, and so is a number with no unit, which says nothing about
// which was meant.
var sizeUnits = []struct {
	name  string
	bytes Size
}{{"TiB", 1 << 40}, {"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10}}

func parseSize(s string) (Size, error) {
	for _, u := range sizeUnits {
		digits, ok := strings.CutSuffix(s, u.name)
		if !ok {
			continue
		}
		n, err := strconv.ParseUint(strings.TrimSpace(digits), 10, 63)
		if err == nil && n > 0 && Size(n) <= math.MaxInt64/u.bytes {
			return Size(n) * u.bytes, nil
		}
		break
	}
	return 0, fmt.Errorf("%s is not a size such as 20GiB", shown(s))
}

// UnmarshalYAML reads a size from the config file. The error is of the decoder's own type, so it is
// told beside every other one the file has.
func (s *Size) UnmarshalYAML(n *yaml.Node) error {
	size, err := parseSize(n.Value)
	if err != nil {
		return &yaml.TypeError{Errors: []string{fmt.Sprintf("line %d: %v", n.Line, err)}}
	}
	*s = size
	return nil
}

// String is the size as it is written, in the largest unit that leaves nothing over.
func (s Size) String() string {
	name, bytes := s.unit()
	return fmt.Sprintf("%d%s", s/bytes, name)
}

// Amount is n bytes to read beside s: in the same unit, to two decimals and rounded up, so that what
// is over s never reads as s.
func (s Size) Amount(n int64) string {
	name, bytes := s.unit()
	return fmt.Sprintf("%.2f%s", math.Ceil(float64(n)/float64(bytes)*100)/100, name)
}

func (s Size) unit() (name string, bytes Size) {
	for _, u := range sizeUnits {
		if s >= u.bytes && s%u.bytes == 0 {
			return u.name, u.bytes
		}
	}
	return " bytes", 1
}
