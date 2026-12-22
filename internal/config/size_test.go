package config

import (
	"strings"
	"testing"
)

func TestParseSize(t *testing.T) {
	for s, want := range map[string]Size{
		"20GiB":      20 << 30,
		"1500 MiB":   1500 << 20,
		"1KiB":       1 << 10,
		"8388607TiB": 8388607 << 40, // the most an int64 holds
	} {
		if got, err := parseSize(s); err != nil || got != want {
			t.Errorf("parseSize(%q) = %d, %v, want %d", s, got, err, want)
		}
	}
	for _, s := range []string{
		"", "0", "0GiB", "20", "21474836480", // no unit says which was meant, and zero is no limit anybody asks for
		"20GB", "20G", "20Gi", "20gib", // a GB is not 2^30 bytes to everybody
		"-20GiB", "+20GiB", "1.5GiB", "2e1GiB", "1_000MiB", "0x14GiB", "GiB", "20GiBGiB", "20GiB 5MiB",
		"8388608TiB", "9223372036854775807KiB", "99999999999999999999GiB", // more than an int64 holds
	} {
		if got, err := parseSize(s); err == nil || got != 0 {
			t.Errorf("parseSize(%q) = %d, %v, want an error", s, got, err)
		}
	}
}

func TestSizeReadsAsItIsWritten(t *testing.T) {
	for want, s := range map[string]Size{
		"20GiB": 20 << 30, "1TiB": 1 << 40, "1500MiB": 1500 << 20, "3KiB": 3 << 10, "1023 bytes": 1023, "0 bytes": 0,
	} {
		if got := s.String(); got != want {
			t.Errorf("%d bytes read %q, want %q", int64(s), got, want)
		}
	}
}

// An amount is read beside a size, so it is in the same unit, and one that is over never reads as the
// size itself.
func TestAmountReadsBesideItsSize(t *testing.T) {
	for _, tc := range []struct {
		size Size
		n    int64
		want string
	}{
		{20 << 30, 20 << 30, "20.00GiB"},
		{20 << 30, 20<<30 + 1, "20.01GiB"},
		{20 << 30, 37<<30 + 1<<29, "37.50GiB"},
		{1500 << 20, 2 << 30, "2048.00MiB"},
		{2000 << 30, 2001 << 30, "2001.00GiB"},
		{1 << 40, 1<<40 + 1, "1.01TiB"},
		{20 << 30, 0, "0.00GiB"},
	} {
		if got := tc.size.Amount(tc.n); got != tc.want {
			t.Errorf("%d bytes beside %s read %q, want %q", tc.n, tc.size, got, tc.want)
		}
	}
}

// A limit on the size of a repository is set in the file or by its variable, and one that cannot be
// read stops the run like every other setting.
func TestMaxRepoSize(t *testing.T) {
	if got := Default().Backup.MaxRepoSize; got != 0 {
		t.Errorf("the default limit is %s, want none", got)
	}
	c, err := loadDoc(t, "backup:\n  maxRepoSize: 20GiB\n")
	if err != nil || c.Backup.MaxRepoSize != 20<<30 {
		t.Fatalf("maxRepoSize: 20GiB = %v, %v", c, err)
	}
	for value, want := range map[string]string{
		"20GB":     `line 2: "20GB" is not a size such as 20GiB`,
		"20":       `line 2: "20" is not a size such as 20GiB`,
		"1.5":      `line 2: "1.5" is not a size such as 20GiB`,
		"":         "line 2: backup.maxRepoSize takes a size such as 20GiB, and it is empty",
		"[20GiB]":  `line 2: "" is not a size such as 20GiB`,
		"&a 20GiB": "", // an anchor is no part of the value
	} {
		_, err := loadDoc(t, "backup:\n  maxRepoSize: "+value+"\n")
		if want == "" {
			if err != nil {
				t.Errorf("maxRepoSize: %s refused: %v", value, err)
			}
			continue
		}
		if err == nil || !strings.HasSuffix(err.Error(), want) || strings.Count(err.Error(), "line 2") != 1 {
			t.Errorf("maxRepoSize: %s = %v, want it to end in %q and to say it once", value, err, want)
		}
	}

	t.Setenv("GITDR_BACKUP_MAXREPOSIZE", "1TiB")
	if c, err := Load(""); err != nil || c.Backup.MaxRepoSize != 1<<40 {
		t.Errorf("GITDR_BACKUP_MAXREPOSIZE=1TiB = %v, %v", c, err)
	}
}
