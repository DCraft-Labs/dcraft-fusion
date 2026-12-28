package files

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"

	"dcraft/platform/internal/connect"
)

type azureStore struct {
	cl   *container.Client
	name string
}

var accountName = regexp.MustCompile(`^[a-z0-9]{3,24}$`)

func openAzure(_ context.Context, set connect.Settings) (store, error) {
	if err := set.Need("account", "container"); err != nil {
		return nil, err
	}
	fail := func(text string) (store, error) { return nil, connect.Fatal(errors.New(text)) }
	account, name := set.Str("account"), set.Str("container")
	base := set.Str("endpoint")
	if base == "" {
		if !accountName.MatchString(account) {
			return fail("the storage account must have 3 to 24 small letters and digits, without .blob.core.windows.net")
		}
		base = "https://" + account + ".blob.core.windows.net"
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" || u.User != nil || u.RawQuery != "" {
		return fail("the endpoint must look like https://account.blob.core.windows.net")
	}
	address := u.JoinPath(name).String()
	s := &azureStore{name: name}
	how := set.Str("sign_in")
	client, _ := connect.HTTP(0)
	options := &container.ClientOptions{ClientOptions: azcore.ClientOptions{Transport: client}}
	if how == "account key" {
		if err := set.Need("account_key"); err != nil {
			return nil, err
		}
		key, err := container.NewSharedKeyCredential(account, set.Str("account_key"))
		if err != nil {
			return fail("the account key is not valid")
		}
		if s.cl, err = container.NewClientWithSharedKeyCredential(address, key, options); err != nil {
			return fail("the settings of the storage account cannot be used")
		}
		return s, nil
	}
	if u.Scheme != "https" {
		return fail("signing in with an identity needs an https endpoint")
	}
	var who azcore.TokenCredential
	if how == "app registration" {
		if err := set.Need("tenant_id", "client_id", "client_secret"); err != nil {
			return nil, err
		}
		who, err = azidentity.NewClientSecretCredential(set.Str("tenant_id"), set.Str("client_id"), set.Str("client_secret"), nil)
	} else {
		who, err = azidentity.NewDefaultAzureCredential(nil)
	}
	if err != nil {
		return fail("no Azure identity could be used. Check the tenant and client IDs, or the workload identity of the connect service")
	}
	if s.cl, err = container.NewClient(address, who, options); err != nil {
		return fail("the settings of the storage account cannot be used")
	}
	return s, nil
}

func (s *azureStore) list(ctx context.Context, prefix string, each func(object) error) error {
	pages := s.cl.NewListBlobsFlatPager(&container.ListBlobsFlatOptions{Prefix: &prefix})
	for pages.More() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return s.explain("list the files", err)
		}
		if page.Segment == nil {
			continue
		}
		for _, b := range page.Segment.BlobItems {
			if b == nil || b.Name == nil || b.Properties == nil || b.Properties.ETag == nil || b.Properties.LastModified == nil || b.Properties.ContentLength == nil {
				return errors.New("the storage listed a file without its version, time or size")
			}
			if folder := b.Metadata["hdi_isfolder"]; folder != nil && *folder == "true" {
				continue
			}
			if err := each(object{Name: *b.Name, Version: string(*b.Properties.ETag), Size: *b.Properties.ContentLength, Modified: *b.Properties.LastModified}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *azureStore) open(ctx context.Context, o object, from, length int64) (io.ReadCloser, error) {
	tag := azcore.ETag(o.Version)
	out, err := s.cl.NewBlobClient(o.Name).DownloadStream(ctx, &blob.DownloadStreamOptions{
		Range:            blob.HTTPRange{Offset: from, Count: length},
		AccessConditions: &blob.AccessConditions{ModifiedAccessConditions: &blob.ModifiedAccessConditions{IfMatch: &tag}}})
	if err == nil {
		return out.Body, nil
	}
	if bloberror.HasCode(err, bloberror.ConditionNotMet, bloberror.BlobNotFound, bloberror.InvalidRange) {
		return nil, errChanged
	}
	var res *azcore.ResponseError
	if !errors.As(err, &res) {
		return nil, err
	}
	return nil, refusal{s.explain("read "+o.Name, err)}
}

func (s *azureStore) explain(doing string, err error) error {
	var res *azcore.ResponseError
	var login *azidentity.AuthenticationFailedError
	switch {
	case bloberror.HasCode(err, bloberror.AuthenticationFailed):
		return connect.Fatal(errors.New("Azure refused the account key or identity"))
	case bloberror.HasCode(err, bloberror.AuthorizationPermissionMismatch, bloberror.InsufficientAccountPermissions):
		return connect.Fatal(fmt.Errorf("Azure does not allow to %s. Give the identity the role Storage Blob Data Reader on the container %s", doing, s.name))
	case bloberror.HasCode(err, bloberror.AuthorizationFailure):
		return connect.Fatal(fmt.Errorf("Azure does not allow to %s. The firewall of the storage account may block the connect service, or a right is missing", doing))
	case bloberror.HasCode(err, bloberror.ContainerNotFound):
		return connect.Fatal(fmt.Errorf("the container %s does not exist", s.name))
	case bloberror.HasCode(err, bloberror.BlobArchived):
		return connect.Fatal(fmt.Errorf("could not %s: the file is in the archive tier. Move it to another tier, or leave it out", doing))
	case errors.As(err, &login):
		return connect.Fatal(errors.New("Azure refused the identity. Check the tenant ID, client ID and secret, or the workload identity of the connect service"))
	case errors.As(err, &res): // its own text holds the whole answer, so only the code is shown
		return fmt.Errorf("could not %s: Azure answered %d %s", doing, res.StatusCode, strings.TrimSpace(res.ErrorCode))
	}
	return fmt.Errorf("could not %s: %w", doing, err)
}

func (s *azureStore) Close() error { return nil }
