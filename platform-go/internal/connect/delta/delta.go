// Package delta writes Delta Lake tables to Amazon S3, Google Cloud Storage or Azure.
//
// There is no maintained Go library that writes Delta tables, so this package keeps to the
// protocol itself (https://github.com/delta-io/delta/blob/master/PROTOCOL.md), and only to the part
// it needs: Parquet files, deletion vectors, checkpoints. A table that asks for more is refused.
//
// A batch is one version of the table. The files are written first and the version last, with a
// write that the storage refuses when the version exists. So a crash leaves only files nobody sees,
// and two writers never overwrite each other: the slower one reads what the faster one did and
// decides again. A storage that ignores this condition is refused before the first table is made.
package delta

import (
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/aws/smithy-go"
	"github.com/google/uuid"
	"gocloud.dev/blob"
	"gocloud.dev/gcerrors"
	"google.golang.org/api/googleapi"

	"dcraft/platform/internal/connect"
)

func init() { connect.RegisterDestination("delta", open) }

type destination struct {
	bucket func() (*blob.Bucket, error) // the folder of the settings, opened once more
	name   string                       // tells one storage from another in the cache
	keep   int                          // days
	every  time.Duration
	trial  func() (*blob.Bucket, error) // where probe writes, when not in bucket
	tables map[string]*table
	probed bool
	stop   context.CancelFunc
	idle   chan struct{} // closed when the cleaning has stopped
	close  func() error
}

var prefixes = regexp.MustCompile(`^[\p{L}\p{N}_.=-]+(/[\p{L}\p{N}_.=-]+)*$`)

func open(ctx context.Context, s connect.Settings) (connect.Destination, error) {
	if err := s.Need("bucket"); err != nil {
		return nil, err
	}
	folder := strings.Trim(s.Str("folder"), "/")
	if folder != "" && (!prefixes.MatchString(folder) || strings.Contains("/"+folder+"/", "/../")) {
		return nil, connect.Fatal(errors.New("the folder may only have letters, numbers, _, -, = and dots between slashes"))
	}
	root, closing, err := openStore(ctx, s)
	if err != nil {
		return nil, err
	}
	bucket := root
	if folder != "" {
		bucket = func() (*blob.Bucket, error) {
			b, err := root()
			if err != nil {
				return nil, err
			}
			return blob.PrefixedBucket(b, folder+"/"), nil
		}
	}
	name := strings.Join([]string{s.Str("storage"), s.Str("endpoint"), s.Str("account"), s.Str("bucket"), folder}, "\x00")
	d, err := start(bucket, name, s.Int("keep_days", 7), s.Int("seconds_between_versions", 2))
	if err != nil {
		_ = closing()
		return nil, err
	}
	d.close = closing
	return d, nil
}

func start(bucket func() (*blob.Bucket, error), name string, keep, every int) (*destination, error) {
	if keep < 1 || keep > 3650 {
		return nil, connect.Fatal(errors.New("the days that old files are kept must be 1 to 3650"))
	}
	if every < 0 || every > 30 {
		return nil, connect.Fatal(errors.New("the seconds between two versions must be 0 to 30"))
	}
	ctx, stop := context.WithCancel(context.Background())
	d := &destination{bucket: bucket, name: name, keep: keep, every: time.Duration(every) * time.Second, tables: map[string]*table{},
		stop: stop, idle: make(chan struct{}), close: func() error { return nil }}
	go func() {
		defer close(d.idle)
		d.clean(ctx)
	}()
	return d, nil
}

func (d *destination) Close() error {
	d.stop()
	<-d.idle
	for _, t := range d.tables {
		_ = t.b.Close()
	}
	return d.close()
}

// folder opens a folder below the one of the settings. The path ends with a slash.
func (d *destination) folder(path string) (*blob.Bucket, error) {
	b, err := d.bucket()
	if err != nil {
		return nil, connect.Fatal(errors.New("the storage settings cannot be used"))
	}
	return blob.PrefixedBucket(b, path), nil
}

func (d *destination) Check(ctx context.Context) error {
	d.probed = false
	return d.probe(ctx)
}

// probe writes an object twice and wants the second write to be refused. Two writers of a table
// are only safe with a storage that does this. It also shows that all the rights are there.
func (d *destination) probe(ctx context.Context) error {
	if d.probed {
		return nil
	}
	place := d.bucket
	if d.trial != nil {
		place = d.trial
	}
	b, err := place()
	if err != nil {
		return connect.Fatal(errors.New("the storage settings cannot be used"))
	}
	defer b.Close()
	key := "_connect_check_" + uuid.NewString()
	once := func() error {
		return save(ctx, b, key, []byte("{}"), &blob.WriterOptions{IfNotExist: true, ContentType: "application/json"})
	}
	if err := once(); err != nil {
		return storage("writing to the storage", err)
	}
	second := once()
	raw, reading := b.ReadAll(ctx, key)
	list := b.List(&blob.ListOptions{Prefix: key})
	_, listing := list.Next(ctx)
	if err := b.Delete(ctx, key); err != nil {
		return storage("deleting from the storage", err)
	}
	switch {
	case second == nil:
		return connect.Fatal(errors.New("the storage ignores the condition If-None-Match and overwrites objects. Two writers could destroy a Delta table there, so it cannot be used"))
	case gcerrors.Code(second) != gcerrors.FailedPrecondition:
		return storage("testing a conditional write", second)
	case reading != nil:
		return storage("reading from the storage", reading)
	case string(raw) != "{}":
		return errors.New("the storage gave back something else than was written")
	case listing != nil:
		return storage("listing the storage", listing)
	}
	d.probed = true
	return nil
}

// absent says whether an object does not exist. The library also says so when Google Cloud
// Storage forbids the access, which must not look like an empty table.
func absent(err error) bool {
	if gcerrors.Code(err) != gcerrors.NotFound {
		return false
	}
	var g *googleapi.Error
	if errors.As(err, &g) && g.Code != 404 {
		return false
	}
	var a *azcore.ResponseError
	if errors.As(err, &a) {
		return a.ErrorCode != "ContainerNotFound"
	}
	var s smithy.APIError
	return !errors.As(err, &s) || s.ErrorCode() != "NoSuchBucket"
}

// storage gives an error for people, or nil for nil.
func storage(doing string, err error) error {
	if err == nil {
		return nil
	}
	code := ""
	var g *googleapi.Error
	var a *azcore.ResponseError
	var s smithy.APIError
	var n net.Error
	switch {
	case errors.As(err, &s):
		code = s.ErrorCode()
	case errors.As(err, &g):
		code = fmt.Sprint(g.Code)
	case errors.As(err, &a):
		code = a.ErrorCode
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%s was stopped: %w", doing, err)
	case errors.As(err, &n):
		return fmt.Errorf("%s failed, the storage cannot be reached: %w", doing, err)
	default:
		return fmt.Errorf("%s failed: %w", doing, err)
	}
	switch code {
	case "AccessDenied", "Forbidden", "403", "AuthorizationFailure", "AuthorizationPermissionMismatch":
		return connect.Fatal(fmt.Errorf("%s is not allowed. The account needs the rights to read, write, list and delete objects there", doing))
	case "InvalidAccessKeyId", "SignatureDoesNotMatch", "ExpiredToken", "InvalidToken", "401", "AuthenticationFailed", "InvalidAuthenticationInfo":
		return connect.Fatal(fmt.Errorf("%s failed: the storage refuses the sign-in (%s)", doing, code))
	case "NoSuchBucket", "ContainerNotFound":
		return connect.Fatal(fmt.Errorf("%s failed: the bucket or container does not exist", doing))
	case "PermanentRedirect", "AuthorizationHeaderMalformed", "MovedPermanently":
		return connect.Fatal(fmt.Errorf("%s failed: the bucket is in another region", doing))
	}
	return fmt.Errorf("%s failed: the storage answered %s", doing, code)
}
