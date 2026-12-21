package azure

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"

	"gitdr.io/gitdr/internal/dest"
)

// markedCredential is the SDK's default credential chain, used as it is, with what it returns in
// place of a token marked by dest.CredentialError. No request reached the store then, which a caller
// has to be able to tell from the store's answer.
type markedCredential struct{ azcore.TokenCredential }

func (c markedCredential) GetToken(ctx context.Context, opts policy.TokenRequestOptions) (azcore.AccessToken, error) {
	tok, err := c.TokenCredential.GetToken(ctx, opts)
	if err != nil {
		err = dest.CredentialError(ctx, err, "Microsoft Entra", refusal(err))
	}
	return tok, err
}

// refusals are the numbers with which Microsoft Entra turns the identity itself down, from
// Microsoft's list of AADSTS error codes and its troubleshooting pages for workload identity.
//
// The list is what may be called a refusal, and any other number is not one. AADSTS50166 is Entra
// failing to reach the token's issuer and AADSTS50196 is a client that asks in a loop, and either
// can come with the same words as a refusal.
var refusals = map[int]bool{
	53003:   true, // Conditional Access does not let the identity have a token
	70002:   true, // the client's credential did not validate
	70021:   true, // no federated credential matches the token
	70025:   true, // the identity has no federated credential
	700016:  true, // no such application in the tenant
	700024:  true, // the token is outside its validity
	700027:  true, // the token's signature did not validate
	700211:  true, // no federated credential matches the token's issuer
	700212:  true, // no federated credential matches the token's audience
	700213:  true, // no federated credential matches the token's subject
	700223:  true, // the tenant does not allow workload identity federation
	700238:  true, // the tenant does not allow it from this issuer
	7000112: true, // the application is disabled
	7000215: true, // the client secret is not the application's
	7000222: true, // the client secret expired
}

// refusal is Entra's own code, such as AADSTS70021, when err is Entra turning the identity down, and
// "" otherwise.
//
// The number says which error it was. The word beside it does not: 70021 has come with
// invalid_request and with unauthorized_client, and invalid_grant is also how Entra answers a client
// that asked too often. An answer has to be a refusal's in its status too, and in Entra's JSON.
func refusal(err error) string {
	var failed *azidentity.AuthenticationFailedError
	if !errors.As(err, &failed) || failed.RawResponse == nil {
		return ""
	}
	switch failed.RawResponse.StatusCode {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
	default:
		return ""
	}
	body, err := runtime.Payload(failed.RawResponse)
	if err != nil {
		return ""
	}
	var answer struct {
		Numbers []int `json:"error_codes"`
	}
	if json.Unmarshal(body, &answer) != nil {
		return ""
	}
	for _, n := range answer.Numbers {
		if refusals[n] {
			return "AADSTS" + strconv.Itoa(n)
		}
	}
	return ""
}
