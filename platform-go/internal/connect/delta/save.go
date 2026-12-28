package delta

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"gocloud.dev/blob"
)

// In gocloud.dev 0.47.0 a Writer of azureblob panics when Azure refuses what it wrote, and the check of a storage
// provokes such an answer. Only Upload does not go through the broken part. Remove this when the library is repaired.

func azure(b *blob.Bucket) bool {
	var c *container.Client
	return b.As(&c)
}

// save writes an object at once.
func save(ctx context.Context, b *blob.Bucket, key string, body []byte, opts *blob.WriterOptions) error {
	if !azure(b) {
		return b.WriteAll(ctx, key, body, opts)
	}
	one := blob.WriterOptions{}
	if opts != nil {
		one = *opts
	}
	if one.ContentType == "" {
		one.ContentType = "application/octet-stream"
	}
	return b.Upload(ctx, key, bytes.NewReader(body), &one)
}

// begin writes an object in parts. It is there after Close, and not when ctx was cancelled before.
func begin(ctx context.Context, b *blob.Bucket, key, kind string) (io.WriteCloser, error) {
	opts := &blob.WriterOptions{ContentType: kind}
	if !azure(b) {
		return b.NewWriter(ctx, key, opts)
	}
	r, w := io.Pipe()
	s := &stream{PipeWriter: w, done: make(chan error, 1)}
	go func() {
		err := b.Upload(ctx, key, r, opts)
		_ = r.CloseWithError(err) // ends a Write that waits
		s.done <- err
	}()
	return s, nil
}

type stream struct {
	*io.PipeWriter
	done chan error
	once sync.Once
	err  error
}

func (s *stream) Close() error {
	s.once.Do(func() {
		_ = s.PipeWriter.Close()
		s.err = <-s.done
	})
	return s.err
}

// modified says when an object was written, and whether it is there.
func modified(ctx context.Context, b *blob.Bucket, key string) (time.Time, bool, error) {
	if !azure(b) {
		at, err := b.Attributes(ctx, key)
		if absent(err) {
			return time.Time{}, false, nil
		}
		if err != nil {
			return time.Time{}, false, err
		}
		return at.ModTime, true, nil
	}
	// Attributes of azureblob also panics when the answer has no time of creation. Microsoft does not say whether
	// OneLake sends one. The first object of the list is the one with the shortest name, so the object itself.
	o, err := b.List(&blob.ListOptions{Prefix: key}).Next(ctx)
	if errors.Is(err, io.EOF) || err == nil && o.Key != key {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	return o.ModTime, true, nil
}

func exists(ctx context.Context, b *blob.Bucket, key string) (bool, error) {
	_, there, err := modified(ctx, b, key)
	return there, err
}
