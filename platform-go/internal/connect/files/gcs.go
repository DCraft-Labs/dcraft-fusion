package files

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"

	"dcraft/platform/internal/connect"
)

type gcsStore struct {
	cl     *storage.Client
	bucket string
}

func openGCS(ctx context.Context, set connect.Settings) (store, error) {
	if err := set.Need("bucket"); err != nil {
		return nil, err
	}
	opts := []option.ClientOption{option.WithScopes(storage.ScopeReadOnly)}
	if set.Str("sign_in") == "service account key" {
		key := []byte(set.Str("service_account_key"))
		var about struct {
			Type string `json:"type"`
		}
		// Other kinds of credential files can make this service call any address or run a program.
		if json.Unmarshal(key, &about) != nil || about.Type != "service_account" {
			return nil, connect.Fatal(errors.New("the key must be the JSON file of a service account"))
		}
		opts = append(opts, option.WithAuthCredentialsJSON(option.ServiceAccount, key))
	}
	cl, err := storage.NewClient(ctx, opts...)
	if err != nil {
		return nil, connect.Fatal(errors.New("no Google identity could be used. Check the service account key, or the workload identity of the connect service"))
	}
	return &gcsStore{cl: cl, bucket: set.Str("bucket")}, nil
}

func (s *gcsStore) list(ctx context.Context, prefix string, each func(object) error) error {
	q := &storage.Query{Prefix: prefix, Projection: storage.ProjectionNoACL}
	if err := q.SetAttrSelection([]string{"Name", "Generation", "Size", "Updated"}); err != nil {
		return err
	}
	all := s.cl.Bucket(s.bucket).Objects(ctx, q)
	for {
		o, err := all.Next()
		if errors.Is(err, iterator.Done) {
			return nil
		}
		if err != nil {
			return s.explain("list the files", err)
		}
		if err := each(object{Name: o.Name, Version: strconv.FormatInt(o.Generation, 10), Size: o.Size, Modified: o.Updated}); err != nil {
			return err
		}
	}
}

func (s *gcsStore) open(ctx context.Context, o object, from, length int64) (io.ReadCloser, error) {
	generation, err := strconv.ParseInt(o.Version, 10, 64)
	if err != nil {
		return nil, connect.Fatal(errors.New("the storage gave a file version that is not a number"))
	}
	h := s.cl.Bucket(s.bucket).Object(o.Name)
	// With object versioning an old generation can still be read, so ask for the current one.
	r, err := h.If(storage.Conditions{GenerationMatch: generation}).ReadCompressed(true).NewRangeReader(ctx, from, length)
	if err == nil {
		return r, nil
	}
	if errors.Is(err, storage.ErrObjectNotExist) || status(err) == http.StatusPreconditionFailed || status(err) == http.StatusRequestedRangeNotSatisfiable {
		return nil, errChanged
	}
	if status(err) == 0 {
		return nil, err
	}
	return nil, refusal{s.explain("read "+o.Name, err)}
}

func status(err error) int {
	var api *googleapi.Error
	if errors.As(err, &api) {
		return api.Code
	}
	return 0
}

func (s *gcsStore) explain(doing string, err error) error {
	switch c := status(err); {
	case c == http.StatusForbidden:
		right := "storage.objects.list"
		if strings.HasPrefix(doing, "read ") {
			right = "storage.objects.get"
		}
		return connect.Fatal(fmt.Errorf("the storage does not allow to %s. Missing permission: %s on the bucket %s, for example with the role Storage Object Viewer", doing, right, s.bucket))
	case c == http.StatusUnauthorized:
		return connect.Fatal(errors.New("Google refused the service account. Its key may be deleted or disabled"))
	case c == http.StatusNotFound || errors.Is(err, storage.ErrBucketNotExist):
		return connect.Fatal(fmt.Errorf("the bucket %s does not exist", s.bucket))
	case c != 0:
		return fmt.Errorf("could not %s: the storage answered with status %d", doing, c)
	case strings.Contains(err.Error(), "invalid_grant"):
		return connect.Fatal(errors.New("Google refused the service account. Its key may be deleted or disabled"))
	}
	return fmt.Errorf("could not %s: %w", doing, err)
}

func (s *gcsStore) Close() error { return s.cl.Close() }
