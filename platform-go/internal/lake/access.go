package lake

// The same file is in cdc-sink-go and platform-go/internal/lake, which are separate modules. Change both.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"dcraft/platform/internal/netguard"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/io/gocloud/blobfs"
	"github.com/apache/iceberg-go/utils"
	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

var (
	errNoKeys = errors.New("the destination has no keys for this storage, and neither did the catalog hand out any. " +
		"The identity of this installation is not used, because the operator has not switched that on (LAKE_OWN_IDENTITY)")
	errOutside = errors.New("the catalog names files outside the folder that this destination may use, so nothing is read, " +
		"written or deleted there. The operator can allow more folders with LAKE_LOCATION")
	errStorage = errors.New("the catalog names files in a kind of storage that cannot be used. Use s3://, gs:// or abfss://")
)

// config builds the AWS identity. Role credentials renew themselves. Without keys it is the pod's own identity,
// and only when that is allowed (own).
func (a AWS) config(ctx context.Context, own bool) (aws.Config, error) {
	var opts []func(*config.LoadOptions) error
	if a.Region != "" {
		opts = append(opts, config.WithRegion(a.Region))
	}
	switch {
	case a.AccessKeyID != "":
		opts = append(opts, config.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(a.AccessKeyID, a.SecretAccessKey, a.SessionToken)))
	case !own && a.RoleARN != "":
		return aws.Config{}, errNoKeys
	case !own:
		opts = append(opts, config.WithCredentialsProvider(aws.CredentialsProviderFunc(
			func(context.Context) (aws.Credentials, error) { return aws.Credentials{}, errNoKeys })))
	}
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return cfg, err
	}
	// Only now: the pod's identity may come from an address that customers must not reach.
	cfg.HTTPClient = awshttp.NewBuildableClient().WithTransportOptions(func(t *http.Transport) {
		t.MaxIdleConns, t.MaxIdleConnsPerHost, t.MaxConnsPerHost, t.IdleConnTimeout = 256, 256, 2048, 90*time.Second
	}, netguard.Guard)
	if a.RoleARN == "" {
		return cfg, nil
	}
	cfg.Credentials = aws.NewCredentialsCache(stscreds.NewAssumeRoleProvider(sts.NewFromConfig(cfg), a.RoleARN,
		func(o *stscreds.AssumeRoleOptions) {
			o.RoleSessionName = cmp.Or(a.SessionName, sessionName)
			if a.ExternalID != "" {
				o.ExternalID = &a.ExternalID
			}
		}))
	return cfg, nil
}

// notFromCatalogs are storage settings that a catalog or a table may not decide: other servers, files of this
// machine, and the identity of the pod. Only the destination's own settings count.
var notFromCatalogs = []string{iceio.S3ProxyURI, iceio.GCSEndpoint, iceio.GCSServiceHost, iceio.GCSKeyPath, iceio.GCSJSONKey,
	iceio.GCSCredType, iceio.ADLSEndpoint, iceio.ADLSProtocol, iceio.ADLSManagedIdentityEnabled}

// storageAs opens storage with the given AWS identity. Keys in the table's own settings,
// such as short-lived ones handed out by the catalog, still win. With an identity of its own (own)
// the catalog is not asked to sign every request, which is slower.
func (s Settings) storageAs(identity aws.Config, own bool, limit *area) *iceio.Registry {
	reg := new(iceio.Registry) // NewRegistry would copy the built-in entries, and a second registration panics
	ours := s.OwnIdentity || s.installation
	for _, scheme := range iceio.GetRegisteredSchemes() {
		reg.MustRegister(scheme, func(ctx context.Context, at *url.URL, props map[string]string) (iceio.IO, error) {
			props = maps.Clone(props)
			for _, k := range notFromCatalogs {
				if v := s.Properties[k]; v != "" {
					props[k] = v
				} else {
					delete(props, k)
				}
			}
			maps.DeleteFunc(props, func(k, _ string) bool { return strings.HasPrefix(k, iceio.ADLSConnectionStringPrefix) })
			switch at.Scheme {
			case "s3", "s3a", "s3n":
				if utils.GetAWSConfig(ctx) == nil {
					ctx = utils.WithAWSConfig(ctx, &identity)
				}
				if own {
					props[iceio.S3RemoteSigningEnabled] = "false"
				} else if at := props["s3.signer.endpoint"]; at != "" && props["signer.endpoint"] == "" {
					props["signer.endpoint"] = at // Nessie uses the older name, which iceberg-go does not read
				}
			case "gs":
				if !ours && props[iceio.GCSOAuthToken] == "" && props[iceio.GCSJSONKey] == "" && props[iceio.GCSNoAuth] != "true" {
					return nil, errNoKeys
				}
			case "abfs", "abfss", "wasb", "wasbs":
				if !ours && props[iceio.ADLSToken] == "" && props[iceio.ADLSSharedKeyAccountKey] == "" &&
					!slices.ContainsFunc(slices.Collect(maps.Keys(props)), func(k string) bool { return strings.HasPrefix(k, iceio.ADLSSASTokenPrefix) }) {
					return nil, errNoKeys
				}
			default:
				return nil, errStorage
			}
			if !limit.has(at.String()) {
				return nil, errOutside
			}
			store, err := iceio.LoadFS(ctx, props, at.String())
			if err != nil || limit.open() {
				return store, err
			}
			files, ok := store.(blobfs.FileIO)
			if !ok {
				return nil, errStorage
			}
			return &fencedIO{files, limit}, nil
		})
	}
	return reg
}

// area is where a destination may read and write with keys or an identity of this installation. A destination with
// keys of its own has none: its keys are the limit.
type area struct {
	mu      sync.RWMutex
	limited bool
	folders []string
}

func (s Settings) area() (*area, error) {
	if !s.installation && (s.HasKeys() || s.OwnStorage || !s.OwnIdentity) {
		return &area{}, nil
	}
	for _, f := range strings.Split(os.Getenv("LAKE_LOCATION"), ",") {
		if f = strings.TrimSpace(f); f != "" {
			return newArea(strings.Split(os.Getenv("LAKE_LOCATION"), ",")...), nil
		}
	}
	switch {
	case s.installation:
		return &area{}, nil // our own catalog tells it, see configTap
	case strings.Contains(s.Warehouse, "://") && s.Catalog != "biglake":
		return newArea(s.Warehouse), nil
	case s.Catalog == "glue" || s.Catalog == "s3tables" || s.Catalog == "biglake":
		return &area{}, nil // AWS or Google keeps the list of tables, not a server that somebody typed
	}
	return nil, errors.New("the destination uses the identity of this installation, so the operator has to say in which folders it may (LAKE_LOCATION)")
}

func newArea(folders ...string) *area {
	a := &area{limited: true}
	for _, f := range folders {
		if f = strings.TrimSpace(f); f != "" {
			a.folders = append(a.folders, f)
		}
	}
	return a
}

func (a *area) open() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return !a.limited
}

func (a *area) has(file string) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return !a.limited || slices.ContainsFunc(a.folders, func(f string) bool { return Within(f, file) })
}

// Within says whether a file or folder is the folder or lies in it. s3, s3a and s3n name the same storage.
func Within(folder, file string) bool {
	plain := func(p string) string {
		scheme, rest, ok := strings.Cut(p, "://")
		if !ok || scheme == "file" {
			return strings.TrimPrefix(strings.TrimPrefix(p, "file:"), "//")
		}
		if scheme = strings.ToLower(scheme); scheme == "s3a" || scheme == "s3n" {
			scheme = "s3"
		}
		return scheme + "://" + rest
	}
	folder, file = strings.TrimRight(plain(folder), "/"), plain(file)
	if folder == "" || strings.HasSuffix(folder, ":") || slices.Contains(strings.Split(file, "/"), "..") {
		return false
	}
	return file == folder || strings.HasPrefix(file, folder+"/")
}

// configTap learns from the answer of the installation's own catalog where the files of its warehouse are.
type configTap struct {
	http.RoundTripper
	limit *area
}

func (c configTap) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := c.RoundTripper.RoundTrip(r)
	if err != nil || res.StatusCode != http.StatusOK || !strings.HasSuffix(r.URL.Path, "/v1/config") {
		return res, err
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	_ = res.Body.Close()
	if err != nil {
		return nil, err
	}
	res.Body = io.NopCloser(bytes.NewReader(body))
	var answer struct{ Defaults, Overrides map[string]string }
	_ = json.Unmarshal(body, &answer) // the catalog client reports it
	at := cmp.Or(answer.Overrides["warehouse"], answer.Defaults["warehouse"])
	if !strings.Contains(at, "://") {
		slog.Warn("the catalog of this installation does not say where its files are. Set LAKE_LOCATION to keep all tables in that folder")
		return res, nil
	}
	c.limit.mu.Lock()
	defer c.limit.mu.Unlock()
	c.limit.limited, c.limit.folders = true, []string{at}
	return res, nil
}

// fencedIO refuses files outside the area, whatever a catalog, a table or a manifest names.
type fencedIO struct {
	in    blobfs.FileIO
	limit *area
}

func (f *fencedIO) Open(ctx context.Context, name string) (iceio.File, error) {
	if !f.limit.has(name) {
		return nil, errOutside
	}
	return f.in.Open(ctx, name)
}

func (f *fencedIO) ReadFile(ctx context.Context, name string) ([]byte, error) {
	if !f.limit.has(name) {
		return nil, errOutside
	}
	return f.in.ReadFile(ctx, name)
}

func (f *fencedIO) Create(ctx context.Context, name string) (iceio.FileWriter, error) {
	if !f.limit.has(name) {
		return nil, errOutside
	}
	return f.in.Create(ctx, name)
}

func (f *fencedIO) WriteFile(ctx context.Context, name string, p []byte) error {
	if !f.limit.has(name) {
		return errOutside
	}
	return f.in.WriteFile(ctx, name, p)
}

func (f *fencedIO) Stat(ctx context.Context, name string) (fs.FileInfo, error) {
	if !f.limit.has(name) {
		return nil, errOutside
	}
	return f.in.Stat(ctx, name)
}

func (f *fencedIO) WalkDir(ctx context.Context, root string, fn fs.WalkDirFunc) error {
	if !f.limit.has(root) {
		return errOutside
	}
	return f.in.WalkDir(ctx, root, fn)
}

func (f *fencedIO) Remove(ctx context.Context, name string) error {
	if !f.limit.has(name) {
		return errOutside
	}
	return f.in.Remove(ctx, name)
}

func (f *fencedIO) DeleteFiles(ctx context.Context, names []string) ([]string, error) {
	inside := slices.DeleteFunc(slices.Clone(names), func(n string) bool { return !f.limit.has(n) })
	done, err := f.in.DeleteFiles(ctx, inside)
	if len(inside) < len(names) {
		err = errors.Join(err, fmt.Errorf("%d files: %w", len(names)-len(inside), errOutside))
	}
	return done, err
}

func (f *fencedIO) Close() error { return f.in.Close() }
