package gcs

import (
	"context"
	"fmt"
	"net/http"
	"os"

	"cloud.google.com/go/storage"
	"google.golang.org/api/option"
	"google.golang.org/api/option/internaloption"
	htransport "google.golang.org/api/transport/http"

	"gitdr.io/gitdr/internal/dest"
)

// LimitResponses caps every answer Cloud Storage gives b at limit bytes from here on, and marks a
// token the credential chain could not get, so that a refused identity is told from the bucket's
// answer. An answer that runs past the cap ends in dest.ErrResponseTooLarge. The library itself reads
// at most 1 MiB of what a token service answers.
//
// It is for a caller that reads only small answers, such as doctor. A backend that restores or
// copies must never be capped: it would refuse every bundle over the limit.
//
// The library takes the client it sends through when its own is made, so that is made again.
func (b *Backend) LimitResponses(ctx context.Context, limit int64) error {
	connect := authenticated
	if b.endpoint != "" || os.Getenv("STORAGE_EMULATOR_HOST") != "" {
		connect = anonymous // no credential goes to an emulator, whichever way the library is told of one
	}
	hc, err := connect(ctx, limit)
	if err != nil {
		return fmt.Errorf("gcs: new client: %w", err)
	}
	client, err := storage.NewClient(ctx, append(clientOptions(b.endpoint), option.WithHTTPClient(hc))...)
	if err != nil {
		return fmt.Errorf("gcs: new client: %w", err)
	}
	b.client, b.bucket = client, client.Bucket(b.name)
	return nil
}

// authenticated is the client the library would send through, made by the calls it makes itself: its
// default credential chain, for its scopes, under its own transport.
func authenticated(ctx context.Context, limit int64) (*http.Client, error) {
	opts := []option.ClientOption{option.WithScopes(storage.ScopeFullControl, "https://www.googleapis.com/auth/cloud-platform")}
	creds, err := internaloption.AuthCreds(ctx, opts)
	if err != nil {
		return nil, err
	}
	hc, _, err := htransport.NewClient(ctx, append(opts, option.WithAuthCredentials(creds))...)
	if err != nil {
		return nil, err
	}
	hc.Transport = markedTransport{
		next: dest.LimitTransport(hc.Transport, limit),
		token: func(ctx context.Context) error {
			_, err := creds.Token(ctx)
			return err
		},
	}
	return hc, nil
}

func anonymous(ctx context.Context, limit int64) (*http.Client, error) {
	hc, _, err := htransport.NewClient(ctx, option.WithoutAuthentication())
	if err != nil {
		return nil, err
	}
	hc.Transport = dest.LimitTransport(hc.Transport, limit)
	return hc, nil
}
