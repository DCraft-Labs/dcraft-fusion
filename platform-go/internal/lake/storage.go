package lake

// The same file is in cdc-sink-go and platform-go/internal/lake, which are separate modules. Change both.

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"dcraft/platform/internal/netguard"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go/middleware"
)

// useEnvironment gives a destination without storage keys those of this installation (S3_ACCESS_KEY,
// S3_SECRET_KEY, S3_ENDPOINT, S3_REGION). Keys, address and region are one set and never mixed:
//   - A destination with keys or a role of its own, or whose catalog gives access, uses nothing from here.
//   - One with only an address of its own does not either: our keys belong to another storage. This is worth a warning.
//   - One with a catalog other than ours (CATALOG_URI) does not: whoever runs that catalog says which files we open.
//   - Every other one gets the whole set. What it says about how to connect (path style, proxy, timeout) stays.
func (s *Settings) useEnvironment() (warning string) {
	if s.Properties == nil {
		s.Properties = map[string]string{}
	}
	env := environmentStorage()
	if s.OwnStorage || s.HasKeys() {
		return ""
	}
	if s.Catalog == "sql" || !netguard.Same(s.URI, os.Getenv("CATALOG_URI")) {
		if s.OwnIdentity || env[iceio.S3AccessKeyID] == "" || s.Catalog == "glue" || s.Catalog == "s3tables" {
			return ""
		}
		return "The destination has a catalog of its own but no storage keys. The keys of this installation are only for its own " +
			"catalog, so they are not used. If the catalog does not hand out keys, enter them in the destination"
	}
	if own := s.Properties[iceio.S3EndpointURL]; own != "" && !sameAddress(own, env[iceio.S3EndpointURL]) {
		if env[iceio.S3AccessKeyID] == "" {
			return ""
		}
		return "The destination names a storage address but has no storage keys. The keys of this installation are for " +
			"another address, so they are not used. Enter the keys in the destination"
	}
	s.installation = true
	for k, v := range env {
		s.Properties[k] = v
	}
	return ""
}

func sameAddress(a, b string) bool {
	return strings.EqualFold(strings.TrimRight(a, "/"), strings.TrimRight(b, "/"))
}

func environmentStorage() map[string]string {
	props := map[string]string{}
	for k, name := range map[string]string{iceio.S3EndpointURL: "S3_ENDPOINT", iceio.S3AccessKeyID: "S3_ACCESS_KEY",
		iceio.S3SecretAccessKey: "S3_SECRET_KEY", iceio.S3Region: "S3_REGION"} {
		if v := os.Getenv(name); v != "" {
			props[k] = v
		}
	}
	if os.Getenv("SINK_S3_COMPAT") == "1" { // S3-compatible stores that reject some AWS checksum headers
		props["s3.compat-mode"] = "true"
	}
	return props
}

// Encryption is the server-side encryption of the destination's files on S3.
type Encryption struct {
	Type     string `json:"type"` // "", sse-s3, sse-kms, dsse-kms
	KMSKeyID string `json:"kms_key_id"`
}

var encryptions = map[string]types.ServerSideEncryption{"sse-s3": types.ServerSideEncryptionAes256,
	"sse-kms": types.ServerSideEncryptionAwsKms, "dsse-kms": types.ServerSideEncryptionAwsKmsDsse}

// plainWrites remembers when a bucket last took a file without encrypting it as asked. Writing there again is
// tried only now and then: every try leaves one such file.
var plainWrites sync.Map

const plainPause = 10 * time.Minute

// apply makes every file written with this identity ask for the encryption, and refuses a storage that does
// not confirm it. iceberg-go has no setting for it. The catalog's own metadata files are the catalog's business.
func (e Encryption) apply(identity *aws.Config) error {
	if e.Type == "" {
		return nil
	}
	want, known := encryptions[e.Type]
	if !known || (want != types.ServerSideEncryptionAes256 && e.KMSKeyID == "") {
		return fmt.Errorf("server-side encryption %q is unknown or has no key", e.Type)
	}
	var key *string
	if want != types.ServerSideEncryptionAes256 {
		key = &e.KMSKeyID
	}
	unconfirmed := fmt.Errorf("the storage does not confirm the encryption %s that the destination asks for, so nothing more is written", e.Type)
	ask := middleware.InitializeMiddlewareFunc("dcraft/encryption", func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		var bucket *string // of a request that writes
		switch p := in.Parameters.(type) {
		case *s3.PutObjectInput:
			p.ServerSideEncryption, p.SSEKMSKeyId, bucket = want, key, p.Bucket
		case *s3.CreateMultipartUploadInput:
			p.ServerSideEncryption, p.SSEKMSKeyId, bucket = want, key, p.Bucket
		case *s3.CopyObjectInput:
			p.ServerSideEncryption, p.SSEKMSKeyId, bucket = want, key, p.Bucket
		}
		where := e.Type + " " + aws.ToString(bucket)
		if at, ok := plainWrites.Load(where); ok && bucket != nil && time.Since(at.(time.Time)) < plainPause {
			return middleware.InitializeOutput{}, middleware.Metadata{}, unconfirmed
		}
		out, md, err := next.HandleInitialize(ctx, in)
		if err != nil {
			return out, md, err
		}
		got := want
		switch r := out.Result.(type) {
		case *s3.PutObjectOutput:
			got = r.ServerSideEncryption
		case *s3.CreateMultipartUploadOutput:
			got = r.ServerSideEncryption
		case *s3.CopyObjectOutput:
			got = r.ServerSideEncryption
		}
		if got != want {
			plainWrites.Store(where, time.Now())
			return out, md, unconfirmed
		}
		return out, md, nil
	})
	identity.APIOptions = append(identity.APIOptions[:len(identity.APIOptions):len(identity.APIOptions)], func(stack *middleware.Stack) error {
		return stack.Initialize.Add(ask, middleware.Before)
	})
	return nil
}
