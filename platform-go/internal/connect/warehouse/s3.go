package warehouse

import (
	"context"
	"errors"
	"net/url"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"gocloud.dev/blob"
	"gocloud.dev/blob/s3blob"

	"dcraft/platform/internal/connect"
)

// Own is the sign-in with what the machine or the pod of the connect service has.
const Own = "identity of this service"

// S3 says how a bucket is opened.
type S3 struct {
	Bucket, Region, Endpoint string
	SignIn                   string // "access key" or Own
	KeyID, Secret, Token     string
}

// Open gives a function that opens the bucket, each time with the same client.
func (s S3) Open(ctx context.Context) (func() (*blob.Bucket, error), error) {
	if s.Region == "" {
		s.Region = "us-east-1"
	}
	opts := []func(*config.LoadOptions) error{config.WithRegion(s.Region), config.WithRetryMaxAttempts(5)}
	switch s.SignIn {
	case "", "access key":
		if s.KeyID == "" || s.Secret == "" {
			return nil, connect.Fatal(errors.New("the access key ID and the secret access key of the bucket are missing"))
		}
		opts = append(opts, config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(s.KeyID, s.Secret, s.Token)))
	case Own:
	default:
		return nil, connect.Fatal(errors.New("Amazon S3 needs the sign-in with an access key or the " + Own))
	}
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, connect.Fatal(errors.New("the AWS settings of the connect service cannot be read"))
	}
	if s.Endpoint != "" && !Address(s.Endpoint, "http") {
		return nil, connect.Fatal(errors.New("the endpoint must look like https://minio.example.com:9000"))
	}
	o := &s3blob.Options{RequestChecksumCalculation: cfg.RequestChecksumCalculation}
	if s.Endpoint != "" { // other systems than AWS often do not know the newer checksums
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
	}
	guarded, _ := connect.HTTP(0)
	client := s3.NewFromConfig(cfg, func(c *s3.Options) {
		c.HTTPClient = guarded // not in cfg: the service's own sign-in may ask the metadata address
		if s.Endpoint != "" {
			c.BaseEndpoint, c.UsePathStyle = &s.Endpoint, true
			c.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
			c.RequestChecksumCalculation = o.RequestChecksumCalculation
		}
	})
	return func() (*blob.Bucket, error) {
		return s3blob.OpenBucket(context.Background(), client, s.Bucket, o)
	}, nil
}

// Address checks an address that a customer typed. also is a scheme that is allowed beside https.
func Address(text, also string) bool {
	u, err := url.Parse(text)
	return err == nil && u.Host != "" && (u.Scheme == "https" || u.Scheme == also) && u.User == nil && u.RawQuery == "" && u.Fragment == ""
}
