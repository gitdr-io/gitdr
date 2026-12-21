package azure

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"

	"gitdr.io/gitdr/internal/dest"
)

// Only Entra turning the identity down is a refusal: by its own number, in its own JSON, with the
// status of a refusal. The words beside the number decide nothing, since one refusal comes with
// several and Entra's own trouble comes with the same ones.
func TestOnlyEntraRefusingTheIdentityIsARefusal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"no federated credential matches", 400, `{"error":"invalid_request","error_codes":[70021]}`, "AADSTS70021"},
		{"the same, in other words", 401, `{"error":"unauthorized_client","error_codes":[70021]}`, "AADSTS70021"},
		{"the subject matches none", 401, `{"error":"invalid_client","error_codes":[700213]}`, "AADSTS700213"},
		{"a refusal with a second number", 403, `{"error":"access_denied","error_codes":[1,53003]}`, "AADSTS53003"},

		{"a client that asks in a loop", 400, `{"error":"invalid_grant","error_codes":[50196]}`, ""},
		{"an issuer Entra could not reach", 400, `{"error":"invalid_request","error_codes":[50166]}`, ""},
		{"a rate limit", 429, `{"error":"invalid_client","error_codes":[70021]}`, ""},
		{"a gateway's failure", 502, `{"error":"invalid_client","error_codes":[70021]}`, ""},
		{"a server's failure", 503, `{"error":"invalid_client","error_codes":[70021]}`, ""},
		{"a success that could not be used", 200, `{"error_codes":[70021]}`, ""},
		{"the number in the text alone", 401, `{"error":"invalid_client","error_description":"AADSTS70021: m"}`, ""},
		{"a number that is not one", 401, `{"error":"invalid_client","error_codes":["70021"]}`, ""},
		{"no numbers", 401, `{"error":"invalid_client","error_codes":[]}`, ""},
		{"a page", 403, `<html>AADSTS70021</html>`, ""},
		{"nothing", 403, ``, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failed := &azidentity.AuthenticationFailedError{RawResponse: &http.Response{
				StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body)),
			}}
			if got := refusal(fmt.Errorf("DefaultAzureCredential: %w", failed)); got != tc.want {
				t.Errorf("refusal(HTTP %d, %s) = %q, want %q", tc.status, tc.body, got, tc.want)
			}
		})
	}
	for name, err := range map[string]error{
		"a failure with no answer":  &azidentity.AuthenticationFailedError{},
		"nothing in the chain":      azidentity.NewCredentialUnavailableError("AADSTS70021"),
		"an error of another's own": errors.New(`{"error_codes":[70021]}`),
	} {
		if got := refusal(err); got != "" {
			t.Errorf("%s: refusal = %q, want none", name, got)
		}
	}
}

// On Service Fabric the SDK pins the node's certificate, on a transport it has to be able to copy, and
// gives no token over any other. A capped backend still has to get one there.
func TestACappedBackendStillGetsAServiceFabricToken(t *testing.T) {
	node := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Secret") != "s" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"token_type":"Bearer","access_token":"t","resource":"https://storage.azure.com","expires_on":%d}`, time.Now().Add(time.Hour).Unix())
	}))
	t.Cleanup(node.Close)
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "AZURE_") || strings.HasPrefix(k, "IDENTITY_") || strings.HasPrefix(k, "MSI_") {
			t.Setenv(k, "")
			if err := os.Unsetenv(k); err != nil {
				t.Fatal(err)
			}
		}
	}
	thumbprint := sha1.Sum(node.Certificate().Raw)
	t.Setenv("AZURE_TOKEN_CREDENTIALS", "ManagedIdentityCredential")
	t.Setenv("IDENTITY_ENDPOINT", node.URL)
	t.Setenv("IDENTITY_HEADER", "s")
	t.Setenv("IDENTITY_SERVER_THUMBPRINT", strings.ToUpper(hex.EncodeToString(thumbprint[:])))

	b, err := New(context.Background(), Options{Account: "gitdr", Container: "backups"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// What the container would be asked with. Nothing is asked of it: the transport stops there.
	var bearer string
	stop := errors.New("the request is not sent")
	real := http.DefaultTransport
	http.DefaultTransport = roundTrip(func(r *http.Request) (*http.Response, error) {
		bearer = r.Header.Get("Authorization")
		return nil, stop
	})
	t.Cleanup(func() { http.DefaultTransport = real })
	if err := b.LimitResponses(1 << 20); err != nil {
		t.Fatal(err)
	}
	ctx := policy.WithRetryOptions(context.Background(), policy.RetryOptions{MaxRetries: -1})
	if _, err := b.VerifyWorm(ctx); !errors.Is(err, stop) || errors.Is(err, dest.ErrNoCredentials) {
		t.Errorf("VerifyWorm = %v, want it to get as far as the container", err)
	}
	if bearer != "Bearer t" {
		t.Errorf("the container would be asked with %q, want the node's token", bearer)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// SPEC.md lists the refusals for whoever reads doctor's output. A code in one list and not in the
// other is a wrong contract, whichever way round.
func TestTheSpecListsTheseRefusals(t *testing.T) {
	spec, err := os.ReadFile("../../../SPEC.md")
	if err != nil {
		t.Fatal(err)
	}
	row := regexp.MustCompile(`(?m)^\| Microsoft Entra[^|]*\|(.*)\|$`).FindSubmatch(spec)
	if row == nil {
		t.Fatal("SPEC.md has no row for these refusals")
	}
	var listed, want []string
	for _, m := range regexp.MustCompile("`([^`]+)`").FindAllSubmatch(row[1], -1) {
		listed = append(listed, string(m[1]))
	}
	for code := range refusals {
		want = append(want, fmt.Sprintf("AADSTS%d", code))
	}
	slices.Sort(listed)
	slices.Sort(want)
	if !slices.Equal(listed, want) {
		t.Errorf("SPEC.md lists %v\nthe code refuses with %v", listed, want)
	}
}
