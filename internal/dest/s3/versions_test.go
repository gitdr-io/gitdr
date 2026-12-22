package s3_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"gitdr.io/gitdr/internal/dest"
	s3backend "gitdr.io/gitdr/internal/dest/s3"
)

const versionedKey = "github.com/octo/hello/2026-06-13/hello.bundle"

// versionsPage is a ListVersionsResult with entries in it. next is where the store says the rest
// begins, a key and a version id, empty when this is the last page.
func versionsPage(entries, nextKey, nextID string) string {
	more := "<IsTruncated>false</IsTruncated>"
	if nextKey != "" {
		more = "<IsTruncated>true</IsTruncated><NextKeyMarker>" + nextKey + "</NextKeyMarker><NextVersionIdMarker>" + nextID + "</NextVersionIdMarker>"
	}
	return "<ListVersionsResult><Name>b</Name>" + more + entries + "</ListVersionsResult>"
}

func storedVersion(key, id string, size, second int, latest bool) string {
	return fmt.Sprintf("<Version><Key>%s</Key><VersionId>%s</VersionId><IsLatest>%v</IsLatest><LastModified>2026-06-13T12:00:%02dZ</LastModified><Size>%d</Size></Version>",
		key, id, latest, second, size)
}

func deleteMarker(key, id string, second int, latest bool) string {
	return fmt.Sprintf("<DeleteMarker><Key>%s</Key><VersionId>%s</VersionId><IsLatest>%v</IsLatest><LastModified>2026-06-13T12:00:%02dZ</LastModified></DeleteMarker>",
		key, id, latest, second)
}

// listVersions is what Versions gives for key, one word each: the id, the size, or "hides" for a
// marker, and the second it was written.
func listVersions(t *testing.T, b *s3backend.Backend, key string) ([]string, error) {
	t.Helper()
	var got []string
	for v, err := range b.Versions(context.Background(), key) {
		if err != nil {
			return got, err
		}
		what := fmt.Sprint(v.Size)
		if v.Hides {
			what = "hides"
		}
		got = append(got, fmt.Sprintf("%s:%s:%d", v.ID, what, v.Written.Second()))
	}
	return got, nil
}

// The versions of one object, newest first, with the delete markers among them. A prefix also matches
// the keys that begin with it, a manifest's signature for one, and none of theirs is given.
func TestVersionsAreTheOnesOfOneObject(t *testing.T) {
	other := versionedKey + ".old"
	for _, tc := range []struct {
		name, entries string
		want          string
	}{
		{"one", storedVersion(versionedKey, "null", 7, 1, true), "null:7:1"},
		{"nothing stored", "", ""},
		{"only a longer key", storedVersion(other, "x", 9, 1, true), ""},
		{"written over, twice",
			storedVersion(versionedKey, "c", 3, 9, true) + storedVersion(versionedKey, "b", 5, 4, false) + storedVersion(versionedKey, "a", 7, 1, false) +
				storedVersion(other, "x", 9, 8, true) + deleteMarker(other, "y", 5, false),
			"c:3:9 b:5:4 a:7:1"},
		{"deleted",
			storedVersion(versionedKey, "a", 7, 1, false) + deleteMarker(versionedKey, "m", 4, true),
			"m:hides:4 a:7:1"},
		{"deleted in the second it was written",
			storedVersion(versionedKey, "a", 7, 1, false) + deleteMarker(versionedKey, "m", 1, true),
			"m:hides:1 a:7:1"},
		{"deleted, then written over in the same second",
			storedVersion(versionedKey, "b", 5, 4, true) + storedVersion(versionedKey, "a", 7, 1, false) + deleteMarker(versionedKey, "m", 4, false),
			"b:5:4 m:hides:4 a:7:1"},
		{"written over, deleted, and a longer key deleted after",
			storedVersion(versionedKey, "b", 5, 4, false) + storedVersion(versionedKey, "a", 7, 1, false) + storedVersion(other, "x", 9, 2, false) +
				deleteMarker(versionedKey, "m", 6, true) + deleteMarker(other, "y", 9, true),
			"m:hides:6 b:5:4 a:7:1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newReaderStore(t, xmlAnswer(http.StatusOK, versionsPage(tc.entries, "", "")))
			got, err := listVersions(t, newReaderBackend(t, store.URL), versionedKey)
			if err != nil || strings.Join(got, " ") != tc.want {
				t.Errorf("versions = %v, %v, want %q", got, err, tc.want)
			}
			seen := store.seen()
			if len(seen) != 1 {
				t.Fatalf("%d requests: %v", len(seen), seen)
			}
			q, err := url.ParseQuery(strings.TrimPrefix(seen[0], "GET "))
			if err != nil || !q.Has("versions") || q.Get("prefix") != versionedKey {
				t.Errorf("asked %q, want the versions under the key", seen[0])
			}
		})
	}
}

// The oldest version is on the last page, and it is the one worth having.
func TestVersionsReadsEveryPageOfOneObject(t *testing.T) {
	other := versionedKey + ".old"
	pages := map[string]string{
		"":  versionsPage(storedVersion(versionedKey, "d", 1, 9, true), versionedKey, "d"),
		"d": versionsPage(deleteMarker(versionedKey, "c", 8, false)+storedVersion(versionedKey, "b", 2, 7, false), versionedKey, "b"),
		// Done here, whatever the store still has under longer keys.
		"b": versionsPage(storedVersion(versionedKey, "a", 3, 1, false)+storedVersion(other, "x", 9, 1, true), other, "x"),
	}
	store := newReaderStore(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if from := q.Get("version-id-marker"); (from == "") != (q.Get("key-marker") == "") {
			t.Errorf("asked %q: a page begins at a key and a version of it", r.URL.RawQuery)
		}
		page, ok := pages[q.Get("version-id-marker")]
		if !ok {
			t.Errorf("asked for the page after %q", q.Get("version-id-marker"))
		}
		xmlAnswer(http.StatusOK, page)(w, r)
	})
	b := newReaderBackend(t, store.URL)
	got, err := listVersions(t, b, versionedKey)
	if want := "d:1:9 c:hides:8 b:2:7 a:3:1"; err != nil || strings.Join(got, " ") != want {
		t.Errorf("versions = %v, %v, want %q", got, err, want)
	}
	if n := len(store.seen()); n != 3 {
		t.Errorf("%d requests, want 3", n)
	}
	// And no page nobody wants.
	for range b.Versions(context.Background(), versionedKey) {
		break
	}
	if n := len(store.seen()); n != 4 {
		t.Errorf("%d requests, want one more for the first version alone", n)
	}
}

// A listing that cannot go on says so. Ending it there would read as "there is no older version", and
// asking again would never end.
func TestVersionsFailsOnAListingThatDoesNotGoOn(t *testing.T) {
	first := storedVersion(versionedKey, "d", 1, 9, true)
	for name, page := range map[string]string{
		"the same page every time": versionsPage(first, versionedKey, "d"),
		"no word on where the rest is": strings.Replace(versionsPage(first, versionedKey, "d"),
			"<NextKeyMarker>"+versionedKey+"</NextKeyMarker><NextVersionIdMarker>d</NextVersionIdMarker>", "", 1),
	} {
		t.Run(name, func(t *testing.T) {
			store := newReaderStore(t, xmlAnswer(http.StatusOK, page))
			_, err := listVersions(t, newReaderBackend(t, store.URL), versionedKey)
			if err == nil || !strings.Contains(err.Error(), "there are more") {
				t.Errorf("err = %v, want it said that the listing did not go on", err)
			}
			if n := len(store.seen()); n > 2 {
				t.Errorf("%d requests", n)
			}
		})
	}
}

// A store that does not have the call keeps no versions, so there is none, and nothing went wrong.
func TestVersionsFromAStoreThatKeepsNone(t *testing.T) {
	store := newReaderStore(t, xmlAnswer(http.StatusNotImplemented, `<Error><Code>NotImplemented</Code><Message>ListObjectVersions not implemented</Message></Error>`))
	if got, err := listVersions(t, newReaderBackend(t, store.URL), versionedKey); err != nil || len(got) != 0 {
		t.Errorf("versions = %v, %v, want none", got, err)
	}
}

// Something that is not S3 has not said that there are no older versions.
func TestVersionsFromSomethingThatIsNotS3(t *testing.T) {
	store := newReaderStore(t, xmlAnswer(http.StatusOK, "<html><body>welcome</body></html>"))
	if _, err := listVersions(t, newReaderBackend(t, store.URL), versionedKey); !errors.Is(err, dest.ErrNotStorageAPI) {
		t.Errorf("err = %v, want ErrNotStorageAPI", err)
	}
}

// A refusal names what the call takes, on AWS and on Backblaze B2, whose keys have names of their own
// for it. Any other failure is told as it is.
func TestARefusedVersionNamesThePermission(t *testing.T) {
	const refusal = `<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`
	read := func(b *s3backend.Backend) error {
		_, err := b.GetVersion(context.Background(), versionedKey, "a")
		return err
	}
	list := func(b *s3backend.Backend) error {
		_, err := listVersions(t, b, versionedKey)
		return err
	}
	for _, tc := range []struct {
		name       string
		ask        func(*s3backend.Backend) error
		permission []string
	}{
		{"to list", list, []string{"s3:ListBucketVersions on the bucket", "listFiles"}},
		{"to read", read, []string{"s3:GetObjectVersion", "readFiles"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refusing := newReaderStore(t, xmlAnswer(http.StatusForbidden, refusal))
			err := tc.ask(newReaderBackend(t, refusing.URL))
			if err == nil || !strings.Contains(err.Error(), "AccessDenied") {
				t.Fatalf("err = %v, want the store's refusal", err)
			}
			for _, p := range tc.permission {
				if !strings.Contains(err.Error(), p) {
					t.Errorf("err = %v, want it to name %s", err, p)
				}
			}
			failing := newReaderStore(t, xmlAnswer(http.StatusInternalServerError, `<Error><Code>InternalError</Code><Message>try again</Message></Error>`))
			if err := tc.ask(newReaderBackend(t, failing.URL)); err == nil || strings.Contains(err.Error(), "this takes") {
				t.Errorf("err = %v, want the failure and no permission, which would not help", err)
			}
		})
	}
}

func TestGetVersionAsksForThatVersion(t *testing.T) {
	store := newReaderStore(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "what gitdr stored") })
	rc, err := newReaderBackend(t, store.URL).GetVersion(context.Background(), versionedKey, "a+b/c=")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	if b, err := io.ReadAll(rc); err != nil || string(b) != "what gitdr stored" {
		t.Errorf("read %q, %v", b, err)
	}
	q, err := url.ParseQuery(strings.TrimPrefix(store.seen()[0], "GET "))
	if err != nil || q.Get("versionId") != "a+b/c=" {
		t.Errorf("asked %q, want version a+b/c=", store.seen()[0])
	}
}
