package azure

import (
	"net/http"

	"gitdr.io/gitdr/internal/dest"
)

// LimitResponses caps every answer b reads at limit bytes from here on: the container's, Resource
// Manager's, and the ones the credential chain gets from Microsoft Entra. An answer that runs past
// the cap ends in dest.ErrResponseTooLarge.
//
// It is for a caller that reads only small answers, such as doctor. A backend that restores or
// copies must never be capped: it would refuse every bundle over the limit.
//
// The SDK's clients take their transport when they are made, so they are made again, from the same
// options.
func (b *Backend) LimitResponses(limit int64) error {
	capped, err := b.again(&http.Client{Transport: dest.LimitTransport(http.DefaultTransport, limit)})
	if err != nil {
		return err
	}
	*b = *capped
	return nil
}
