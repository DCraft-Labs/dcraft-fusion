package lake

import (
	"cmp"
	"context"

	iceio "github.com/apache/iceberg-go/io"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// EncryptionOf returns the server-side encryption of a stored file: AES256, aws:kms, "none", or "" when
// the storage does not say (it is not S3).
func EncryptionOf(ctx context.Context, store iceio.IO, path string) (string, error) {
	f, err := store.Open(ctx, path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var answer s3.GetObjectOutput
	if blob, ok := f.(interface{ As(any) bool }); !ok || !blob.As(&answer) {
		return "", nil
	}
	return cmp.Or(string(answer.ServerSideEncryption), "none"), nil
}

// Confirms reports whether a file with this encryption has what the destination asks for.
func (e Encryption) Confirms(seen string) bool {
	return e.Type == "" || seen == "" || seen == string(encryptions[e.Type])
}
