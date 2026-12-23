package dest

import (
	"strings"
	"testing"
)

// A listing is taken up to its bounds and refused past them. gitdr's own let through twenty times what
// five years of a run an hour leave in one folder.
func TestAListingEndsAtItsBounds(t *testing.T) {
	const everyHourForFiveYears = 87_648
	for _, tc := range []struct {
		name string
		most ListingBounds
		held int // objects the listing has already
		key  int // the length of one more key
		says string
	}{
		{"the last object there is room for", ListingBounds{Objects: 10}, 9, 5, ""},
		{"one more", ListingBounds{Objects: 10}, 10, 5, "10 objects"},
		{"the last byte there is room for", ListingBounds{KeyBytes: 50}, 0, 50, ""},
		{"one more", ListingBounds{KeyBytes: 50}, 0, 51, "0 objects"},
		{"a real folder, twenty times over", ListingBounds{}, 20 * everyHourForFiveYears, 60, ""},
		{"gitdr's own bound on objects", ListingBounds{}, maxListedObjects, 60, "2000000 objects"},
		{"gitdr's own bound on their keys", ListingBounds{}, maxListedKeyBytes / 1024, 1024, "131072 objects"},
		{"the longest key there is", ListingBounds{}, 0, 3 * 1024, ""},
		{"a longer one", ListingBounds{}, 0, 3*1024 + 1, "3073 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := Listing{Most: tc.most, Objects: make([]Object, tc.held, tc.held+1), keyBytes: tc.held * tc.key}
			err := l.Add(Object{Key: strings.Repeat("k", tc.key)})
			if tc.says == "" {
				if err != nil || len(l.Objects) != tc.held+1 {
					t.Errorf("Add gave %v and holds %d objects, want one more than %d", err, len(l.Objects), tc.held)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Errorf("Add gave %v, want a refusal at %s", err, tc.says)
			}
		})
	}

	for name, l := range map[string]*Listing{
		"3 pages":    {Most: ListingBounds{Pages: 3}},
		"5000 pages": {},
	} {
		pages := 0
		var err error
		for ; err == nil && pages < 10_000; pages++ {
			err = l.NextPage()
		}
		if err == nil || !strings.Contains(err.Error(), name) || pages-1 != l.pages {
			t.Errorf("NextPage gave %v after %d pages, want a refusal at %s", err, pages-1, name)
		}
	}
}
