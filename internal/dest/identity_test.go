package dest_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"gitdr.io/gitdr/internal/dest"
)

// A credential the chain did not give is marked with what happened, once: the identity was refused,
// the run ended first, or there was no credential. The SDK's error stays inside for the log.
func TestCredentialErrorSaysWhatHappened(t *testing.T) {
	sdk := errors.New("the SDK's own words")
	stopped, stop := context.WithCancel(context.Background())
	stop()
	late, done := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer done()

	for _, tc := range []struct {
		name    string
		ctx     context.Context
		code    string
		refused bool
		marked  error // nil for a refusal
	}{
		{"nothing to present", context.Background(), "", false, dest.ErrNoCredentials},
		{"a refusal", context.Background(), "AccessDenied", true, nil},
		{"a refusal that came as the run ended", stopped, "AccessDenied", true, nil},
		{"a run that was stopped", stopped, "", false, context.Canceled},
		{"a run that ran out of time", late, "", false, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := dest.CredentialError(tc.ctx, sdk, "STS", tc.code)
			if !errors.Is(err, sdk) {
				t.Errorf("%v lost the SDK's error", err)
			}
			var refused *dest.IdentityRefusedError
			if got := errors.As(err, &refused); got != tc.refused {
				t.Fatalf("%v is a refusal: %v, want %v", err, got, tc.refused)
			}
			if tc.refused {
				if refused.Service != "STS" || refused.Code != tc.code || !strings.Contains(err.Error(), "STS refused this identity (AccessDenied)") {
					t.Errorf("refusal = %+v, %q", refused, err)
				}
			}
			for _, mark := range []error{dest.ErrNoCredentials, context.Canceled, context.DeadlineExceeded} {
				if got, want := errors.Is(err, mark), mark == tc.marked; got != want {
					t.Errorf("%v is %v: %v, want %v", err, mark, got, want)
				}
			}
		})
	}
}
