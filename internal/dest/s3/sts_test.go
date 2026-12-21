package s3_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitdr.io/gitdr/internal/dest"
	s3backend "gitdr.io/gitdr/internal/dest/s3"
)

// newWebIdentityBackend is newReaderBackend with a role it assumes at sts, with a token in a file, in
// place of the static key.
func newWebIdentityBackend(t *testing.T, endpoint, sts string) *s3backend.Backend {
	t.Helper()
	newReaderBackend(t, endpoint) // for the environment it leaves, and nothing of the caller's in it
	for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"} {
		if err := os.Unsetenv(k); err != nil {
			t.Fatal(err)
		}
	}
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("a.b.c"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_ENDPOINT_URL_STS", sts)
	t.Setenv("AWS_ROLE_ARN", "arn:aws:iam::111111111111:role/gitdr")
	t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", token)
	b, err := s3backend.New(context.Background(), s3backend.Options{
		Bucket: "b", Region: "us-east-1", Endpoint: endpoint, UsePathStyle: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// An answer from STS is capped for every command, not only doctor, and the bucket's answers are not:
// a bundle is larger than any cap would be.
func TestAnAnswerFromSTSIsCappedAndABundleIsNot(t *testing.T) {
	const bundle = 3 << 20
	keys := `<AssumeRoleWithWebIdentityResponse><AssumeRoleWithWebIdentityResult><Credentials><AccessKeyId>ASIA</AccessKeyId>` +
		`<SecretAccessKey>s</SecretAccessKey><SessionToken>t</SessionToken><Expiration>` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) +
		`</Expiration></Credentials></AssumeRoleWithWebIdentityResult></AssumeRoleWithWebIdentityResponse>`

	for _, tc := range []struct {
		name   string
		answer string
		want   error
	}{
		{"an answer of ordinary length", keys, nil},
		{"a long one", strings.Replace(keys, "<Credentials>", "<Padding>"+strings.Repeat("x", 2<<20)+"</Padding><Credentials>", 1), dest.ErrResponseTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sts := httptest.NewServer(xmlAnswer(http.StatusOK, tc.answer))
			t.Cleanup(sts.Close)
			store := newReaderStore(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(bytes.Repeat([]byte("b"), bundle))
			})
			b := newWebIdentityBackend(t, store.URL, sts.URL)

			rc, err := b.Get(context.Background(), "k")
			if tc.want != nil {
				if err == nil {
					_ = rc.Close() // an answer left open would hold the fake store open too
				}
				if !errors.Is(err, tc.want) || !errors.Is(err, dest.ErrNoCredentials) {
					t.Errorf("Get = %v, want no credential, because the answer was too large", err)
				}
				if n := len(store.seen()); n != 0 {
					t.Errorf("the bucket was asked %d times without a credential", n)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.Copy(io.Discard, rc)
			if cerr := rc.Close(); err != nil || cerr != nil || got != bundle {
				t.Errorf("read %d bytes, %v, close %v; want all %d", got, err, cerr, bundle)
			}
		})
	}
}
