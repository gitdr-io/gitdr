package gcs

import (
	"errors"
	"os"
	"regexp"
	"slices"
	"testing"
)

// The errors Google's auth library gives for a token have no type of their own, so the text is read.
// Only an answer of a refusal's status and word, at the very start of the error, is a refusal.
func TestOnlyGoogleRefusingTheIdentityIsARefusal(t *testing.T) {
	const exchange, key = "credentials: status code ", "auth: cannot fetch token: "
	for _, tc := range []struct {
		name, err, want string
	}{
		{"the attribute condition", exchange + `400: {"error":"unauthorized_client","error_description":"The given credential is rejected by the attribute condition."}`, "unauthorized_client"},
		{"a token that was not accepted", exchange + `400: {"error":"invalid_grant","error_description":"m"}`, "invalid_grant"},
		{"a pool that is gone", exchange + `400: {"error":"invalid_target"}`, "invalid_target"},
		{"a service account", exchange + "403: {\n  \"error\": {\n    \"code\": 403,\n    \"status\": \"PERMISSION_DENIED\"\n  }\n}\n", "PERMISSION_DENIED"},
		{"a revoked key", key + "400\nResponse: " + `{"error":"invalid_grant","error_description":"Invalid JWT Signature."}`, "invalid_grant"},
		{"a key of an account that is gone", key + "401\nResponse: " + `{"error":"invalid_client"}`, "invalid_client"},

		{"a server's failure", exchange + `503: {"error":"invalid_grant"}`, ""},
		{"a rate limit", exchange + `429: {"error":"quota_exceeded"}`, ""},
		{"a refusal's word on a rate limit", exchange + `429: {"error":"invalid_grant"}`, ""},
		{"a request Google could not take", exchange + `400: {"error":"invalid_request"}`, ""},
		{"a word of another case", exchange + `400: {"error":"Invalid_Grant"}`, ""},
		{"a page", exchange + `403: <html>{"error":"invalid_grant"}</html>`, ""},
		{"an answer with more after it", exchange + `400: {"error":"invalid_grant"} {"error":"invalid_grant"}`, ""},
		{"an answer cut short", exchange + `400: {"error":"invalid_grant","error_description":"m`, ""},
		{"an empty answer", exchange + `403: `, ""},
		{"an answer that is no object", exchange + `403: ["invalid_grant"]`, ""},
		{"a null error", exchange + `403: {"error":null}`, ""},
		{"a list for an error", exchange + `403: {"error":["invalid_grant"]}`, ""},
		{"a refusal repeated inside another error", `Get "https://x": ` + exchange + `400: {"error":"invalid_grant"}`, ""},
		{"a refusal repeated in a later line", "credentials: unable to generate access token\n" + exchange + `400: {"error":"invalid_grant"}`, ""},
		{"a file that could not be read", "credentials: failed to open credential file: open /x: no such file or directory", ""},
		{"nothing", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := refusal(errors.New(tc.err)); got != tc.want {
				t.Errorf("refusal(%q) = %q, want %q", tc.err, got, tc.want)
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
	row := regexp.MustCompile(`(?m)^\| Google's token services[^|]*\|(.*)\|$`).FindSubmatch(spec)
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
