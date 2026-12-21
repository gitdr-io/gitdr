package gcs

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"

	"gitdr.io/gitdr/internal/dest"
)

// markedTransport asks for the access token itself, ahead of the authenticated client that would ask
// for it inside the request, so that a token the credential chain could not get is marked by
// dest.CredentialError and never taken for the bucket's answer. The chain keeps the token it gets,
// so the client under this finds it there and nobody is asked twice.
type markedTransport struct {
	next  http.RoundTripper
	token func(context.Context) error
}

func (t markedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.token(req.Context()); err != nil {
		if req.Body != nil {
			_ = req.Body.Close() // a RoundTripper closes it on an error too
		}
		return nil, dest.CredentialError(req.Context(), err, "Google", refusal(err))
	}
	return t.next.RoundTrip(req)
}

// refusals are the words with which Google turns the identity itself down: the OAuth errors of its
// Security Token Service and of its token endpoint, and the statuses of the IAM API that mints a
// token for a service account.
//
// The list is what may be called a refusal, and any other word is not one: invalid_request is a
// request Google could not take, and quota_exceeded a project over its rate.
var refusals = map[string]bool{
	"invalid_client":      true, // the client the token names is not known
	"invalid_grant":       true, // the token or the key was not accepted
	"invalid_target":      true, // the pool or provider is disabled, deleted or was never there
	"unauthorized_client": true, // the provider's attribute condition rejected the token
	"PERMISSION_DENIED":   true, // IAM: this identity may not use the service account
	"UNAUTHENTICATED":     true, // IAM: the token was not accepted
}

// tokenAnswer is the text of the errors in which Google's auth library repeats what a token service
// answered: the token exchange and the service account's token first, then a service account's key.
// It gives the first two no type, so the text is all there is to read. It is read from its very
// start, and all of the rest has to be the answer, so that words inside an answer decide nothing.
var tokenAnswer = regexp.MustCompile(`(?s)\A(?:credentials: status code (\d{3}): |auth: cannot fetch token: (\d{3})\nResponse: )(.*)\z`)

// refusal is Google's own word, such as invalid_grant, when err is Google turning the identity down,
// and "" otherwise. The answer has to be a refusal's in its status as well as in its word: a page, or
// a server's failure, is not one.
func refusal(err error) string {
	m := tokenAnswer.FindStringSubmatch(err.Error())
	if m == nil {
		return ""
	}
	switch m[1] + m[2] {
	case "400", "401", "403":
	default:
		return ""
	}
	// OAuth's answer has the word itself as its error, and the IAM API's an object with a status.
	var answer struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal([]byte(m[3]), &answer) != nil {
		return ""
	}
	var word string
	if json.Unmarshal(answer.Error, &word) != nil {
		var api struct {
			Status string `json:"status"`
		}
		if json.Unmarshal(answer.Error, &api) != nil {
			return ""
		}
		word = api.Status
	}
	if !refusals[word] {
		return ""
	}
	return word
}
