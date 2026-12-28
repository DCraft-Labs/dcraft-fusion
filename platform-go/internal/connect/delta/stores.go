package delta

import (
	"context"
	"errors"
	"net/url"
	"regexp"

	gcs "cloud.google.com/go/storage"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"gocloud.dev/blob"
	"gocloud.dev/blob/azureblob"
	"gocloud.dev/blob/gcsblob"
	"google.golang.org/api/option"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/warehouse"
)

const own = warehouse.Own

type opener = func() (*blob.Bucket, error)

func none() error { return nil }

func wrong(text string) (opener, func() error, error) {
	return nil, none, connect.Fatal(errors.New(text))
}

// openStore gives a function that opens the bucket, and one that ends the client.
func openStore(ctx context.Context, s connect.Settings) (opener, func() error, error) {
	switch s.Str("storage") {
	case "", "Amazon S3 or compatible":
		return openS3(ctx, s)
	case "Google Cloud Storage":
		return openGoogle(s)
	case "Azure Blob Storage":
		return openAzure(s)
	}
	return wrong("the kind of storage is not known")
}

func openS3(ctx context.Context, s connect.Settings) (opener, func() error, error) {
	open, err := warehouse.S3{Bucket: s.Str("bucket"), Region: s.Str("region"), Endpoint: s.Str("endpoint"), SignIn: s.Str("sign_in"),
		KeyID: s.Str("access_key_id"), Secret: s.Str("secret_access_key"), Token: s.Str("session_token")}.Open(ctx)
	return open, none, err
}

func address(text, also string) bool { return warehouse.Address(text, also) }

func openGoogle(s connect.Settings) (opener, func() error, error) {
	opts := []option.ClientOption{option.WithScopes(gcs.ScopeReadWrite)}
	switch s.Str("sign_in") {
	case "service account key":
		if err := s.Need("service_account_key"); err != nil {
			return nil, none, err
		}
		key := []byte(s.Str("service_account_key"))
		if err := warehouse.GoogleKey(key, string(option.ServiceAccount)); err != nil {
			return nil, none, connect.Fatal(err)
		}
		opts = append(opts, option.WithAuthCredentialsJSON(option.ServiceAccount, key))
	case own:
	default:
		return wrong("Google Cloud Storage needs the sign-in with a service account key or the " + own)
	}
	client, err := gcs.NewClient(context.Background(), opts...)
	if err != nil {
		return wrong("no Google identity could be used. Check the service account key, or the identity of the connect service")
	}
	return func() (*blob.Bucket, error) {
		return gcsblob.OpenBucket(context.Background(), nil, s.Str("bucket"), &gcsblob.Options{Client: client})
	}, client.Close, nil
}

// entra signs in to Microsoft Entra ID.
func entra(s connect.Settings) (who azcore.TokenCredential, err error) {
	if s.Str("sign_in") == own {
		who, err = azidentity.NewDefaultAzureCredential(nil)
	} else if err = s.Need("tenant_id", "client_id", "client_secret"); err != nil {
		return nil, err
	} else {
		who, err = azidentity.NewClientSecretCredential(s.Str("tenant_id"), s.Str("client_id"), s.Str("client_secret"), nil)
	}
	if err != nil {
		return nil, connect.Fatal(errors.New("no Azure identity could be used. Check the tenant and client IDs, or the identity of the connect service"))
	}
	return who, nil
}

var accounts = regexp.MustCompile(`^[a-z0-9]{3,24}$`)

func openAzure(s connect.Settings) (opener, func() error, error) {
	if err := s.Need("account"); err != nil {
		return nil, none, err
	}
	account, base := s.Str("account"), s.Str("endpoint")
	if !accounts.MatchString(account) {
		return wrong("the storage account must have 3 to 24 small letters and digits, without .blob.core.windows.net")
	}
	if base == "" {
		base = "https://" + account + ".blob.core.windows.net"
	}
	how, also := s.Str("sign_in"), "https"
	if how == "account key" {
		also = "http" // the key only signs the requests, it is not sent
	}
	if !address(base, also) {
		return wrong("the endpoint must look like https://account.blob.core.windows.net")
	}
	u, _ := url.Parse(base)
	where := u.JoinPath(s.Str("bucket")).String()
	guarded, _ := connect.HTTP(0)
	options := &container.ClientOptions{ClientOptions: azcore.ClientOptions{Transport: guarded}}
	var client *container.Client
	var who azcore.TokenCredential
	var err error
	switch how {
	case "account key":
		if err := s.Need("account_key"); err != nil {
			return nil, none, err
		}
		key, err := container.NewSharedKeyCredential(account, s.Str("account_key"))
		if err != nil {
			return wrong("the account key is not valid")
		}
		if client, err = container.NewClientWithSharedKeyCredential(where, key, options); err != nil {
			return wrong("the settings of the storage account cannot be used")
		}
	case "app registration", own:
		if who, err = entra(s); err != nil {
			return nil, none, err
		}
	default:
		return wrong("Azure needs the sign-in with an account key, an app registration or the " + own)
	}
	if who != nil {
		if client, err = container.NewClient(where, who, options); err != nil {
			return wrong("the settings of the storage account cannot be used")
		}
	}
	return func() (*blob.Bucket, error) { return azureblob.OpenBucket(context.Background(), client, nil) }, none, nil
}
