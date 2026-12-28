package files

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"

	"dcraft/platform/internal/connect"
)

type s3Store struct {
	cl     *s3.Client
	bucket string
}

func openS3(ctx context.Context, set connect.Settings) (store, error) {
	if err := set.Need("bucket"); err != nil {
		return nil, err
	}
	cfg, err := AWS(ctx, set)
	if err != nil {
		return nil, err
	}
	end := set.Str("endpoint")
	if end != "" {
		if u, err := url.Parse(end); err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" || u.User != nil {
			return nil, connect.Fatal(errors.New("the endpoint must look like https://minio.example.com:9000"))
		}
	}
	client, _ := connect.HTTP(0)
	cl := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.HTTPClient = client // not in cfg: the service's own sign-in may ask the metadata address
		if end != "" {
			o.BaseEndpoint = &end
			o.UsePathStyle = true
			// Other systems than AWS often do not know the newer checksums.
			o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
			o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		}
	})
	return &s3Store{cl: cl, bucket: set.Str("bucket")}, nil
}

// AWS signs in as the settings of a source say: an access key or the role of this service,
// and then a role to assume. Kinesis uses it too.
func AWS(ctx context.Context, set connect.Settings) (aws.Config, error) {
	opts := []func(*config.LoadOptions) error{config.WithRegion(or(set.Str("region"), "us-east-1")), config.WithRetryMaxAttempts(5)}
	if set.Str("sign_in") == "access key" {
		if err := set.Need("access_key_id", "secret_access_key"); err != nil {
			return aws.Config{}, err
		}
		opts = append(opts, config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(
			set.Str("access_key_id"), set.Str("secret_access_key"), set.Str("session_token"))))
	}
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return aws.Config{}, connect.Fatal(errors.New("the AWS settings of the connect service cannot be read"))
	}
	if role := set.Str("role_arn"); role != "" {
		cfg.Credentials = aws.NewCredentialsCache(stscreds.NewAssumeRoleProvider(sts.NewFromConfig(cfg), role, func(o *stscreds.AssumeRoleOptions) {
			o.RoleSessionName = "connect"
			if id := set.Str("external_id"); id != "" {
				o.ExternalID = &id
			}
		}))
	}
	return cfg, nil
}

func (s *s3Store) list(ctx context.Context, prefix string, each func(object) error) error {
	pages := s3.NewListObjectsV2Paginator(s.cl, &s3.ListObjectsV2Input{Bucket: &s.bucket, Prefix: &prefix})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return s.explain("list the files", err)
		}
		for _, o := range page.Contents {
			if err := each(object{Name: aws.ToString(o.Key), Version: aws.ToString(o.ETag), Size: aws.ToInt64(o.Size), Modified: aws.ToTime(o.LastModified)}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *s3Store) open(ctx context.Context, o object, from, length int64) (io.ReadCloser, error) {
	out, err := s.cl.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: &o.Name, IfMatch: &o.Version,
		Range: aws.String(fmt.Sprintf("bytes=%d-%d", from, from+length-1))})
	if err != nil {
		switch code(err) {
		case "PreconditionFailed", "NoSuchKey", "InvalidRange":
			return nil, errChanged
		case "":
			return nil, err // the network: worth another try
		}
		return nil, refusal{s.explain("read "+o.Name, err)}
	}
	return out.Body, nil
}

func code(err error) string {
	var api smithy.APIError
	if errors.As(err, &api) {
		return api.ErrorCode()
	}
	return ""
}

func (s *s3Store) explain(doing string, err error) error {
	switch c := code(err); c {
	case "AccessDenied", "Forbidden", "403":
		right := "s3:ListBucket on arn:aws:s3:::" + s.bucket
		if strings.HasPrefix(doing, "read ") {
			right = "s3:GetObject on arn:aws:s3:::" + s.bucket + "/*, and kms:Decrypt if the files are encrypted with a KMS key"
		}
		return connect.Fatal(fmt.Errorf("the storage does not allow to %s. Missing right: %s", doing, right))
	case "NoSuchBucket":
		return connect.Fatal(fmt.Errorf("the bucket %s does not exist", s.bucket))
	case "InvalidAccessKeyId":
		return connect.Fatal(errors.New("the storage does not know this access key"))
	case "SignatureDoesNotMatch":
		return connect.Fatal(errors.New("the secret access key is wrong"))
	case "ExpiredToken", "InvalidToken":
		return connect.Fatal(errors.New("the session token has expired or is wrong"))
	case "PermanentRedirect", "AuthorizationHeaderMalformed", "IllegalLocationConstraintException", "MovedPermanently", "301":
		return connect.Fatal(fmt.Errorf("the bucket %s is in another region. Enter its region", s.bucket))
	case "InvalidObjectState":
		return connect.Fatal(fmt.Errorf("could not %s: the file is in an archive such as Glacier. Restore it, or leave it out", doing))
	case "":
		if strings.Contains(err.Error(), "failed to retrieve credentials") || strings.Contains(err.Error(), "failed to refresh cached credentials") {
			return connect.Fatal(errors.New("no AWS identity could be used. Check that the connect service has a role, and that it may assume the role you entered (sts:AssumeRole, trust policy, external ID)"))
		}
		return fmt.Errorf("could not %s: %w", doing, err)
	default:
		return fmt.Errorf("could not %s: the storage answered %s", doing, c)
	}
}

func (s *s3Store) Close() error { return nil }

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
