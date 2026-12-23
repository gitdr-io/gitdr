package dest

import (
	"cmp"
	"fmt"
)

// List hands a listing back whole, so all of it is in memory at once, and a store that never says it is
// done would fill that. These end a listing that goes on past any real one.
//
// List is asked for one day's copy of a repository, which is four keys, and for an organization's
// manifests, which are two keys a run however many repositories it has: 3,652 after five years of a run
// a day, and 87,648 of a run an hour. The first two are over twenty times that, at 60 bytes a key.
//
// A store that goes up to them takes gitdr's heap to about 600 MB, and to 1.7 GB when the four
// repositories copied at once (backup.concurrency) all list at the same time.
const (
	maxListedObjects  = 2_000_000
	maxListedKeyBytes = 128 << 20

	// maxListingPages is for pages that bring nothing, which the other two do not see. A full page is
	// 1,000 objects, or 5,000 on Azure, so it leaves room for a store that sends them less than half
	// full. Google's library turns the pages itself, and past an empty one gitdr cannot stop it.
	maxListingPages = 5_000

	// maxKeyBytes is the longest key gitdr takes from a listing, because an error can name one. A key is
	// at most 1,024 bytes on S3 and Google, and 1,024 characters on Azure, which are up to three bytes
	// each.
	maxKeyBytes = 3 << 10
)

// ListingBounds are the most a backend takes from one listing. 0 is gitdr's own bound; a test sets one
// it can reach.
type ListingBounds struct {
	Objects  int // how many objects
	KeyBytes int // the bytes of all their keys
	Pages    int // how many answers they came in
}

// Listing gathers the objects of one listing, up to its bounds.
type Listing struct {
	Most     ListingBounds
	Objects  []Object
	keyBytes int
	pages    int
}

// NextPage counts one more page, before it is asked for, or refuses the listing.
func (l *Listing) NextPage() error {
	if l.pages >= cmp.Or(l.Most.Pages, maxListingPages) {
		return l.Refuse(fmt.Sprintf("the listing is not over after %d pages", l.pages))
	}
	l.pages++
	return nil
}

// Add takes one more object, or refuses the listing.
func (l *Listing) Add(o Object) error {
	if len(o.Key) > maxKeyBytes {
		return l.Refuse(fmt.Sprintf("a key in the listing has %d bytes, which no storage allows", len(o.Key)))
	}
	if len(l.Objects) >= cmp.Or(l.Most.Objects, maxListedObjects) ||
		l.keyBytes+len(o.Key) > cmp.Or(l.Most.KeyBytes, maxListedKeyBytes) {
		return l.Refuse("the listing is longer than any real bucket's")
	}
	l.keyBytes += len(o.Key)
	l.Objects = append(l.Objects, o)
	return nil
}

// Refuse is the error that ends a listing gitdr does not take: why, and how far gitdr followed it.
func (l *Listing) Refuse(why string) error {
	return fmt.Errorf("%s; gitdr stopped at %d objects, with %d bytes of keys", why, len(l.Objects), l.keyBytes)
}
