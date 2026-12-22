package s3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithy "github.com/aws/smithy-go"

	"gitdr.io/gitdr/internal/dest"
)

var _ dest.VersionReader = (*Backend)(nil)

// Versions lists what the bucket holds under key, newest first, with ListObjectVersions (read-only).
//
// The call takes a prefix, so it also gives the versions of every longer key that starts with this
// one, as the key of a manifest's signature does. Keys come in order, and the shortest is the first of
// them, so the listing is done at the first key that is not this one.
func (b *Backend) Versions(ctx context.Context, key string) iter.Seq2[dest.Version, error] {
	return func(yield func(dest.Version, error) bool) {
		in := &awss3.ListObjectVersionsInput{Bucket: aws.String(b.bucket), Prefix: aws.String(key)}
		for {
			page, err := b.client.ListObjectVersions(ctx, in, answers("ListVersionsResult"))
			if code(err) == "NotImplemented" {
				return // a store without the call keeps no versions
			}
			if err != nil {
				err = takes(err, "s3:ListBucketVersions on the bucket, or listFiles on a Backblaze B2 key")
				yield(dest.Version{}, fmt.Errorf("s3: list the versions of %q: %w", key, err))
				return
			}
			versions, last := versionsOf(page, key)
			for _, v := range versions {
				if !yield(v, nil) {
					return
				}
			}
			if last {
				return
			}
			from, id := aws.ToString(page.NextKeyMarker), aws.ToString(page.NextVersionIdMarker)
			if from == "" || from == aws.ToString(in.KeyMarker) && id == aws.ToString(in.VersionIdMarker) {
				yield(dest.Version{}, fmt.Errorf("s3: list the versions of %q: the store says that there are more, and not from where", key))
				return
			}
			in.KeyMarker, in.VersionIdMarker = page.NextKeyMarker, page.NextVersionIdMarker
		}
	}
}

// versionsOf is the versions a page holds of the object at key, newest first, and whether there can be
// no more of them on the next page.
//
// The page has delete markers in a list of their own, and each of the two lists is in order. What
// puts them together is the time, which on AWS is in whole seconds, and the store's word on which one
// is the newest.
func versionsOf(page *awss3.ListObjectVersionsOutput, key string) (versions []dest.Version, last bool) {
	last = !aws.ToBool(page.IsTruncated)
	stored, markers := page.Versions, page.DeleteMarkers
	for len(stored) > 0 || len(markers) > 0 {
		var name *string
		var v dest.Version
		if len(stored) == 0 || len(markers) > 0 && newer(markers[0], stored[0]) {
			m := markers[0]
			name, markers = m.Key, markers[1:]
			v = dest.Version{ID: aws.ToString(m.VersionId), Written: aws.ToTime(m.LastModified), Hides: true}
		} else {
			o := stored[0]
			name, stored = o.Key, stored[1:]
			v = dest.Version{ID: aws.ToString(o.VersionId), Size: aws.ToInt64(o.Size), Written: aws.ToTime(o.LastModified)}
		}
		if aws.ToString(name) != key {
			last = true
			continue
		}
		versions = append(versions, v)
	}
	return versions, last
}

func newer(m s3types.DeleteMarkerEntry, o s3types.ObjectVersion) bool {
	if aws.ToBool(m.IsLatest) || aws.ToBool(o.IsLatest) {
		return aws.ToBool(m.IsLatest)
	}
	return aws.ToTime(m.LastModified).After(aws.ToTime(o.LastModified))
}

// GetVersion opens one version of the object at key for reading (read-only). Caller closes the reader.
func (b *Backend) GetVersion(ctx context.Context, key, id string) (io.ReadCloser, error) {
	out, err := b.client.GetObject(ctx, &awss3.GetObjectInput{
		Bucket: aws.String(b.bucket), Key: aws.String(key), VersionId: aws.String(id),
	})
	if err != nil {
		err = takes(err, "s3:GetObjectVersion on its objects, or readFiles on a Backblaze B2 key")
		return nil, fmt.Errorf("s3: get version %q of %q: %w", id, key, err)
	}
	return out.Body, nil
}

// takes adds the permission a call takes to an error that is the store refusing it.
func takes(err error, permission string) error {
	if code(err) != "AccessDenied" {
		return err
	}
	return fmt.Errorf("the store refused, and this takes %s: %w", permission, err)
}

// code is the store's own code for the error it answered with, "" when it answered with none.
func code(err error) string {
	if api, ok := errors.AsType[smithy.APIError](err); ok {
		return api.ErrorCode()
	}
	return ""
}
