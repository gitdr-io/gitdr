package s3

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"testing"

	smithy "github.com/aws/smithy-go"

	"gitdr.io/gitdr/internal/dest"
)

// Only STS turning the identity down is a refusal: by its own code, from the last call made. What is
// built here is what the SDK returns, a failed call inside the calls that needed it.
func TestOnlySTSRefusingTheIdentityIsARefusal(t *testing.T) {
	call := func(service, operation string, err error) error {
		return &smithy.OperationError{ServiceID: service, OperationName: operation, Err: err}
	}
	api := func(code string) error { return &smithy.GenericAPIError{Code: code, Message: "m"} }
	needing := func(err error) error { // as the S3 client wraps a credential it could not get
		return call("S3", "GetObjectLockConfiguration", fmt.Errorf("get identity: get credentials: %w", err))
	}

	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"the role does not trust the token", needing(call("STS", "AssumeRoleWithWebIdentity", api("AccessDenied"))), "AccessDenied"},
		{"the token was not valid", call("STS", "AssumeRoleWithWebIdentity", api("InvalidIdentityToken")), "InvalidIdentityToken"},
		{"the first of two roles refused", call("STS", "AssumeRole", fmt.Errorf("get identity: %w",
			call("STS", "AssumeRoleWithWebIdentity", api("ExpiredTokenException")))), "ExpiredTokenException"},

		{"the bucket's own AccessDenied", call("S3", "GetObjectLockConfiguration", api("AccessDenied")), ""},
		{"a sign-in service's refusal", needing(call("SSO", "GetRoleCredentials", api("AccessDenied"))), ""},
		{"a role that needs a sign-in that was refused", call("STS", "AssumeRole", call("SSO OIDC", "CreateToken", api("AccessDenied"))), ""},
		{"STS could not reach the token's issuer", call("STS", "AssumeRoleWithWebIdentity", api("IDPCommunicationError")), ""},
		{"an answer the SDK could not read", call("STS", "AssumeRoleWithWebIdentity", api("UnknownError")), ""},
		{"a code of another case", call("STS", "AssumeRoleWithWebIdentity", api("accessdenied")), ""},
		{"no answer at all", call("STS", "AssumeRoleWithWebIdentity", http.ErrHandlerTimeout), ""},
		{"an error outside any call", api("AccessDenied"), ""},
		{"a file that could not be read", errors.New("failed to retrieve jwt from provided source"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := refusal(tc.err); got != tc.want {
				t.Errorf("refusal(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}

// An API error is the bucket's answer only when a request was sent to it. Inside a credential that
// failed, or a run that ended while one was asked for, the same type is another service's.
func TestAnAPIErrorInsideACredentialIsNotTheBucketsAnswer(t *testing.T) {
	denied := &smithy.OperationError{ServiceID: "STS", OperationName: "AssumeRole", Err: &smithy.GenericAPIError{Code: "AccessDenied"}}
	stopped, stop := context.WithCancel(context.Background())
	stop()
	call := func(err error) error {
		return &smithy.OperationError{ServiceID: "S3", OperationName: "GetObjectLockConfiguration", Err: err}
	}

	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"the bucket's own", call(&smithy.GenericAPIError{Code: "AccessDenied"}), true},
		{"a refused identity", call(dest.CredentialError(context.Background(), denied, "STS", "AccessDenied")), false},
		{"no credential", call(dest.CredentialError(context.Background(), denied, "STS", "")), false},
		{"a run that ended meanwhile", call(dest.CredentialError(stopped, denied, "STS", "")), false},
		{"no answer at all", call(http.ErrHandlerTimeout), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, got := bucketsAnswer(tc.err)
			if got != tc.want || (got && api.ErrorCode() != "AccessDenied") {
				t.Errorf("bucketsAnswer(%v) = %v, %v; want %v", tc.err, api, got, tc.want)
			}
		})
	}
}

// SPEC.md lists the refusals for whoever reads doctor's output. A code in one list and not in the
// other is a wrong contract, whichever way round.
func TestTheSpecListsTheseRefusals(t *testing.T) {
	spec, err := os.ReadFile("../../../SPEC.md")
	if err != nil {
		t.Fatal(err)
	}
	row := regexp.MustCompile(`(?m)^\| AWS STS[^|]*\|(.*)\|$`).FindSubmatch(spec)
	if row == nil {
		t.Fatal("SPEC.md has no row for these refusals")
	}
	var listed, want []string
	for _, m := range regexp.MustCompile("`([^`]+)`").FindAllSubmatch(row[1], -1) {
		listed = append(listed, string(m[1]))
	}
	for code := range refusals {
		want = append(want, code)
	}
	slices.Sort(listed)
	slices.Sort(want)
	if !slices.Equal(listed, want) {
		t.Errorf("SPEC.md lists %v\nthe code refuses with %v", listed, want)
	}
}
