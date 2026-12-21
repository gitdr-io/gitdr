package s3

import (
	"context"
	"errors"

	"github.com/aws/aws-sdk-go-v2/aws"
	smithy "github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"gitdr.io/gitdr/internal/dest"
)

// markedCredentials is the SDK's default credential chain, used as it is, with what it returns in
// place of a credential marked by dest.CredentialError.
//
// The mark is what tells STS from the bucket. A role is assumed inside the call that needs it, and
// STS's refusal is an API error like S3's own, so the bucket used to be reported as answering
// AccessDenied when it had never been asked.
type markedCredentials struct{ aws.CredentialsProvider }

func (c markedCredentials) Retrieve(ctx context.Context) (aws.Credentials, error) {
	creds, err := c.CredentialsProvider.Retrieve(ctx)
	if err != nil {
		err = dest.CredentialError(ctx, err, "STS", refusal(err))
	}
	return creds, err
}

// ProviderSources passes on where the credential came from, which the SDK puts in its User-Agent.
func (c markedCredentials) ProviderSources() []aws.CredentialSource {
	if p, ok := c.CredentialsProvider.(aws.CredentialProviderSource); ok {
		return p.ProviderSources()
	}
	return nil
}

// refusals are the codes with which STS turns the identity itself down: the token of a web identity,
// or the keys one role assumes another with. From the STS API reference, the errors of
// AssumeRoleWithWebIdentity and AssumeRole and the ones common to every action.
//
// The list is what may be called a refusal, and any other code is not one. IDPCommunicationError is
// STS failing to reach the token's issuer, RegionDisabledException is about the region, and
// UnknownError is the SDK's own word for an answer it could not read, such as a proxy's page.
// InvalidParameterValue is all MinIO's STS says to a token it turns down, and it says the same to a
// role it does not have, so a mistyped ARN would read as a refusal.
var refusals = map[string]bool{
	"AccessDenied":                true, // the role does not trust this identity
	"AccessDeniedException":       true,
	"ExpiredToken":                true,
	"ExpiredTokenException":       true,
	"IDPRejectedClaim":            true,
	"InvalidClientTokenId":        true, // no such access key
	"InvalidIdentityToken":        true, // the token could not be validated
	"SignatureDoesNotMatch":       true, // the secret is not the access key's
	"UnrecognizedClientException": true,
}

// refusal is STS's own code when err is STS turning the identity down, and "" otherwise.
//
// A chain can call more than one service: a role assumed from another role, or from a sign-in
// through SSO. A call that failed is an OperationError inside those of the calls that needed it, so
// the innermost is the one that was answered, and it has to be STS's.
func refusal(err error) string {
	var call, op *smithy.OperationError
	for errors.As(err, &op) {
		call, err = op, op.Err
	}
	var api smithy.APIError
	if call == nil || call.Service() != "STS" || !errors.As(call.Err, &api) || !refusals[api.ErrorCode()] {
		return ""
	}
	return api.ErrorCode()
}

// bucketsAnswer is the API error the bucket itself answered with, if it did. A call that had no
// credential to sign it was never sent, and an API error inside that failure is another service's.
func bucketsAnswer(err error) (smithy.APIError, bool) {
	var refused *dest.IdentityRefusedError
	var api smithy.APIError
	if errors.As(err, &refused) || errors.Is(err, dest.ErrNoCredentials) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || !errors.As(err, &api) {
		return nil, false
	}
	return api, true
}

// identityAnswerLimit is the most gitdr reads of an answer from a service the credential chain asks:
// STS, SSO, the instance's metadata. Those answers are a few kilobytes, and the SDK otherwise reads
// all of one, however long it is.
const identityAnswerLimit = 1 << 20

// capIdentityAnswers is an option for those services' clients. It is not for the S3 client, whose
// answers include whole bundles: LimitResponses caps that one, for doctor.
func capIdentityAnswers(stack *middleware.Stack) error {
	return stack.Deserialize.Add(middleware.DeserializeMiddlewareFunc("gitdr:CapIdentityAnswers",
		func(ctx context.Context, in middleware.DeserializeInput, next middleware.DeserializeHandler) (
			middleware.DeserializeOutput, middleware.Metadata, error,
		) {
			out, md, err := next.HandleDeserialize(ctx, in)
			if resp, ok := out.RawResponse.(*smithyhttp.Response); ok && resp.Body != nil {
				resp.Body = dest.LimitBody(resp.Body, identityAnswerLimit)
			}
			return out, md, err
		}), middleware.After)
}
