package dest

import (
	"context"
	"fmt"
)

// IdentityRefusedError is what a backend returns when the cloud's identity service turned down the
// identity gitdr runs as: AWS STS, Google or Microsoft Entra answered, and the answer was no.
//
// No request reached the store, so it is never the store's answer, and there was a credential to
// present, so it is not ErrNoCredentials either.
type IdentityRefusedError struct {
	// Service is who refused, for a person: "STS", "Google" or "Microsoft Entra".
	Service string
	// Code is the service's own code for the refusal, such as AccessDenied, invalid_grant or
	// AADSTS70021. It is only ever one from the backend's own list of the codes that mean the
	// identity itself was turned down, so nothing else an answer says can arrive here, and an answer
	// gitdr does not know for a refusal is never taken for one.
	Code string
	// Err is the SDK's own error, for the log.
	Err error
}

func (e *IdentityRefusedError) Error() string {
	return fmt.Sprintf("%s refused this identity (%s): %v", e.Service, e.Code, e.Err)
}

func (e *IdentityRefusedError) Unwrap() error { return e.Err }

// CredentialError marks err, which a cloud's default credential chain returned in place of a
// credential, with what happened. code is the identity service's own code when it refused the
// identity, and empty when it did not.
//
// A refusal is a fact however the run ended, so it comes first. Short of one, a chain cut off by the
// end of ctx says nothing about the credential, and the mark is ctx's own error. Anything else is
// ErrNoCredentials. The SDK's error stays inside each.
func CredentialError(ctx context.Context, err error, service, code string) error {
	if code != "" {
		return &IdentityRefusedError{Service: service, Code: code, Err: err}
	}
	if ctx.Err() != nil {
		return fmt.Errorf("%w: %w", ctx.Err(), err)
	}
	return fmt.Errorf("%w: %w", ErrNoCredentials, err)
}
