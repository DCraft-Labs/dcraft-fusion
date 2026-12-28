package lake

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"strings"

	"cloud.google.com/go/storage"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	gocloud "gocloud.dev/blob"
)

// Class is a price class of a storage, by the name the provider uses.
type Class struct {
	Cold     bool  // cheap to keep, but every read, and leaving early, costs extra
	Offline  bool  // files have to be brought back, for hours, before anybody can read them
	MinDays  int   // the provider charges for at least so many days
	MinBytes int64 // and for at least so many bytes of a file
}

// Classes by provider: s3, gcs and azure. Prices are the customer's, never ours.
var Classes = map[string]map[string]Class{
	"s3": {
		"STANDARD": {}, "REDUCED_REDUNDANCY": {}, "EXPRESS_ONEZONE": {}, "INTELLIGENT_TIERING": {},
		"STANDARD_IA":  {Cold: true, MinDays: 30, MinBytes: 128 << 10},
		"ONEZONE_IA":   {Cold: true, MinDays: 30, MinBytes: 128 << 10},
		"GLACIER_IR":   {Cold: true, MinDays: 90, MinBytes: 128 << 10},
		"GLACIER":      {Cold: true, Offline: true, MinDays: 90},
		"DEEP_ARCHIVE": {Cold: true, Offline: true, MinDays: 180},
	},
	"gcs": {
		"STANDARD": {}, "MULTI_REGIONAL": {}, "REGIONAL": {},
		"NEARLINE": {Cold: true, MinDays: 30},
		"COLDLINE": {Cold: true, MinDays: 90},
		"ARCHIVE":  {Cold: true, MinDays: 365},
	},
	"azure": {
		"Hot": {}, "Premium": {}, "Smart": {},
		"Cool":    {Cold: true, MinDays: 30},
		"Cold":    {Cold: true, MinDays: 90},
		"Archive": {Cold: true, Offline: true, MinDays: 180},
	},
}

// maxCopy is the largest object that S3 copies with one request.
const maxCopy = 5 << 30

var (
	// ErrNoClasses means that this storage has only one kind of keeping files.
	ErrNoClasses = errors.New("this storage has no storage classes that can be set")
	// ErrTooLarge means that S3 cannot move the file in one step.
	ErrTooLarge = errors.New("the file is larger than 5 GB")
)

// ClassOf reads the class of a file from what listing its folder said. Both are "" when the storage has none.
func ClassOf(info fs.FileInfo) (provider, class string) {
	obj, ok := info.Sys().(*gocloud.ListObject)
	if !ok {
		return "", ""
	}
	var onS3 types.Object
	var onGCS storage.ObjectAttrs
	var onAzure container.BlobItem
	switch {
	case obj.As(&onS3):
		return "s3", cmp.Or(string(onS3.StorageClass), "STANDARD")
	case obj.As(&onGCS):
		return "gcs", cmp.Or(onGCS.StorageClass, "STANDARD")
	case obj.As(&onAzure):
		if onAzure.Properties == nil || onAzure.Properties.AccessTier == nil {
			return "azure", "Hot"
		}
		return "azure", string(*onAzure.Properties.AccessTier)
	}
	return "", ""
}

// Mover puts files of one folder in another storage class. Their names stay the same, so no table changes.
type Mover struct {
	Provider string
	// KeepsCopies says that the storage keeps, and charges for, the file as it was before. Nil: it does not tell.
	KeepsCopies *bool

	folder, bucket, class string
	s3                    *s3.Client
	gcs                   *storage.Client
	azure                 *container.Client
}

// Mover looks at the storage of the table's folder. It changes nothing.
func (t *Table) Mover(ctx context.Context, class string) (*Mover, error) {
	store, err := t.Table.FS(ctx)
	if err != nil {
		return nil, err
	}
	return newMover(ctx, store, t.Metadata().Location(), class)
}

func newMover(ctx context.Context, store iceio.IO, folder, class string) (*Mover, error) {
	m := &Mover{folder: folder, class: class}
	at, err := url.Parse(folder)
	if err != nil {
		return nil, fmt.Errorf("the table's folder: %w", err)
	}
	m.bucket = at.Host
	if fenced, ok := store.(*fencedIO); ok {
		if !fenced.limit.has(folder) {
			return nil, errOutside
		}
		store = fenced.in
	}
	native, ok := store.(interface{ As(any) bool })
	if !ok {
		return nil, ErrNoClasses
	}
	switch {
	case native.As(&m.s3):
		m.Provider = "s3"
		if got, err := m.s3.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: &m.bucket}); err == nil {
			m.KeepsCopies = aws.Bool(got.Status == types.BucketVersioningStatusEnabled)
		}
	case native.As(&m.gcs):
		m.Provider = "gcs"
		if got, err := m.gcs.Bucket(m.bucket).Attrs(ctx); err == nil {
			soft := got.SoftDeletePolicy != nil && got.SoftDeletePolicy.RetentionDuration > 0
			m.KeepsCopies = aws.Bool(got.VersioningEnabled || soft)
		}
	case native.As(&m.azure):
		m.Provider, m.KeepsCopies = "azure", aws.Bool(false) // the file itself changes its tier
	default:
		return nil, ErrNoClasses
	}
	if to, known := Classes[m.Provider][class]; !known || to.Offline {
		return nil, fmt.Errorf("%w: %q is not a class in which queries can read files", ErrNoClasses, class)
	}
	return m, nil
}

// Move changes the class of one file. fs.ErrNotExist: it is not there any more.
func (m *Mover) Move(ctx context.Context, file string) error {
	if !Within(m.folder, file) {
		return errOutside
	}
	_, rest, _ := strings.Cut(file, "://")
	_, key, _ := strings.Cut(rest, "/")
	switch m.Provider {
	case "s3":
		return m.moveS3(ctx, key)
	case "gcs":
		return m.moveGCS(ctx, key)
	}
	_, err := m.azure.NewBlobClient(key).SetTier(ctx, blob.AccessTier(m.class), nil)
	if bloberror.HasCode(err, bloberror.BlobNotFound) {
		return fs.ErrNotExist
	}
	return err
}

func (m *Mover) moveS3(ctx context.Context, key string) error {
	is, err := m.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &m.bucket, Key: &key})
	if gone := new(types.NotFound); errors.As(err, &gone) {
		return fs.ErrNotExist
	}
	if err != nil {
		return err
	}
	if aws.ToInt64(is.ContentLength) > maxCopy {
		return ErrTooLarge
	}
	in := &s3.CopyObjectInput{Bucket: &m.bucket, Key: &key, CopySource: aws.String((&url.URL{Path: m.bucket + "/" + key}).EscapedPath()),
		CopySourceIfMatch: is.ETag, StorageClass: types.StorageClass(m.class), MetadataDirective: types.MetadataDirectiveCopy}
	if is.ServerSideEncryption != "" { // else the copy gets the bucket's present setting
		in.ServerSideEncryption, in.SSEKMSKeyId, in.BucketKeyEnabled = is.ServerSideEncryption, is.SSEKMSKeyId, is.BucketKeyEnabled
	}
	_, err = m.s3.CopyObject(ctx, in)
	var api smithy.APIError
	if errors.As(err, &api) && api.ErrorCode() == "InvalidStorageClass" {
		return fmt.Errorf("the storage does not know the class %s: %w", m.class, ErrNoClasses)
	}
	return err
}

func (m *Mover) moveGCS(ctx context.Context, key string) error {
	file := m.gcs.Bucket(m.bucket).Object(key)
	is, err := file.Attrs(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return fs.ErrNotExist
	}
	if err != nil {
		return err
	}
	same := storage.Conditions{GenerationMatch: is.Generation}
	c := file.If(same).CopierFrom(file.If(same))
	c.StorageClass, c.ContentType, c.Metadata = m.class, is.ContentType, is.Metadata
	if key, _, ok := strings.Cut(is.KMSKeyName, "/cryptoKeyVersions/"); ok {
		c.DestinationKMSKeyName = key
	}
	_, err = c.Run(ctx)
	return err
}
