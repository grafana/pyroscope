// SPDX-License-Identifier: AGPL-3.0-only
// Provenance-includes-location: https://github.com/cortexproject/cortex/blob/master/pkg/storage/bucket/gcs/bucket_client.go
// Provenance-includes-license: Apache-2.0
// Provenance-includes-copyright: The Cortex Authors.

package gcs

import (
	"context"
	"io"

	"cloud.google.com/go/storage"
	"github.com/go-kit/log"
	"github.com/prometheus/common/model"
	"github.com/thanos-io/objstore"
	"github.com/thanos-io/objstore/exthttp"
	"github.com/thanos-io/objstore/providers/gcs"
	"go.yaml.in/yaml/v3"
	"google.golang.org/api/googleapi"
)

// NewBucketClient creates a new GCS bucket client
func NewBucketClient(ctx context.Context, cfg Config, name string, logger log.Logger) (objstore.Bucket, error) {
	bucketConfig := gcs.Config{
		Bucket:         cfg.BucketName,
		ServiceAccount: cfg.ServiceAccount.String(),
		HTTPConfig: exthttp.HTTPConfig{
			IdleConnTimeout:       model.Duration(cfg.HTTP.IdleConnTimeout),
			ResponseHeaderTimeout: model.Duration(cfg.HTTP.ResponseHeaderTimeout),
			InsecureSkipVerify:    cfg.HTTP.InsecureSkipVerify,
			TLSHandshakeTimeout:   model.Duration(cfg.HTTP.TLSHandshakeTimeout),
			ExpectContinueTimeout: model.Duration(cfg.HTTP.ExpectContinueTimeout),
			MaxIdleConns:          cfg.HTTP.MaxIdleConns,
			MaxIdleConnsPerHost:   cfg.HTTP.MaxIdleConnsPerHost,
			MaxConnsPerHost:       cfg.HTTP.MaxConnsPerHost,
		},
	}

	// Thanos currently doesn't support passing the config as is, but expects a YAML,
	// so we're going to serialize it.
	serialized, err := yaml.Marshal(bucketConfig)
	if err != nil {
		return nil, err
	}

	bkt, err := gcs.NewBucket(ctx, logger, serialized, name, nil)
	if err != nil {
		return nil, err
	}
	return &bucket{Bucket: bkt, handle: bkt.Handle()}, nil
}

type bucket struct {
	objstore.Bucket
	handle *storage.BucketHandle
}

// Upload uses a buffer sized to the object for small unconditional uploads.
// Uploads with options go to the embedded bucket, which validates them and
// applies content type and write conditions.
func (b *bucket) Upload(ctx context.Context, name string, r io.Reader, opts ...objstore.ObjectUploadOption) error {
	size, err := objstore.TryToGetSize(r)
	if len(opts) > 0 || err != nil || size >= googleapi.DefaultUploadChunkSize {
		return b.Bucket.Upload(ctx, name, r, opts...)
	}
	return b.upload(ctx, name, r, uploadChunkSize(size))
}

func (b *bucket) upload(ctx context.Context, name string, r io.Reader, chunkSize int) error {
	w := b.handle.Object(name).NewWriter(ctx)
	w.ChunkSize = chunkSize
	if _, err := io.Copy(w, r); err != nil {
		return err
	}
	return w.Close()
}

func uploadChunkSize(size int64) int {
	return int((size/googleapi.MinUploadChunkSize + 1) * googleapi.MinUploadChunkSize)
}
