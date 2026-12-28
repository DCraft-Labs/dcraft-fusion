package main

// A copy of platform-go/internal/lake/catalog.go: the sink is a separate module with its own image. Change both.
// Only here: lastColumn, because only the sink changes the columns of a table.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"

	"cdcsink/netguard"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/catalog/glue"
	"github.com/apache/iceberg-go/catalog/rest"
	_ "github.com/apache/iceberg-go/catalog/rest/googleauth" // sign-in for BigLake
	"github.com/apache/iceberg-go/catalog/rest/sigv4"
	iceio "github.com/apache/iceberg-go/io"
	_ "github.com/apache/iceberg-go/io/gocloud" // s3, gs and abfs storage
	"github.com/aws/aws-sdk-go-v2/aws"
)

// sessionName is what AWS logs show for a role we take on.
const sessionName = "cdc-sink"

// OpenCatalog connects to the catalog the settings describe.
func OpenCatalog(ctx context.Context, s Settings) (catalog.Catalog, error) {
	identity, err := s.AWS.config(ctx, s.OwnIdentity || s.installation)
	if err != nil {
		return nil, fmt.Errorf("AWS identity: %w", err)
	}
	if err := s.Encryption.apply(&identity); err != nil {
		return nil, err
	}
	limit, err := s.area()
	if err != nil {
		return nil, err
	}
	props := iceberg.Properties(maps.Clone(s.Properties))
	if props == nil {
		props = iceberg.Properties{}
	}
	name := cmp.Or(s.Name, "lake")
	switch s.Catalog {
	case "glue":
		if s.Warehouse != "" {
			props["warehouse"] = s.Warehouse
		}
		identity.Region = cmp.Or(props[glue.Region], identity.Region)
		if endpoint := props[glue.Endpoint]; endpoint != "" {
			// Glue only: the same identity also reads S3, which must keep its own address.
			props[iceio.S3EndpointURL] = cmp.Or(props[iceio.S3EndpointURL], "https://s3."+identity.Region+".amazonaws.com")
			identity.BaseEndpoint = &endpoint
		}
		// Without the registry, files would be read and written with the identity of the pod.
		return glue.NewCatalog(glue.WithName(name), glue.WithAWSConfig(identity), glue.WithAWSProperties(glue.AWSProperties(props)),
			glue.WithIORegistry(s.storageAs(identity, true, limit)))
	case "nessie", "polaris", "rest", "s3tables", "unity", "biglake":
		own := s.HasKeys() || s.Catalog == "s3tables"
		if s.Catalog == "nessie" && !own {
			// Nessie tells a table's signing address only to clients that ask for it.
			props["header.X-Iceberg-Access-Delegation"] = "vended-credentials,remote-signing"
		}
		if err := s.mayAsk(); err != nil {
			return nil, err
		}
		opts, err := restOptions(props, identity)
		if err != nil {
			return nil, err
		}
		var transport http.RoundTripper = netguard.Transport()
		if s.installation && limit.open() {
			transport = configTap{transport, limit}
		}
		if s.Catalog == "nessie" || s.Catalog == "rest" { // "rest" may be a Nessie too
			transport = lastColumn{transport}
		}
		opts = append(opts, rest.WithCustomTransport(transport))
		if s.Warehouse != "" {
			opts = append(opts, rest.WithWarehouseLocation(s.Warehouse))
		}
		return rest.NewCatalog(ctx, name, s.URI, append(opts, rest.WithIORegistry(s.storageAs(identity, own, limit)))...)
	case "sql":
		if s.Warehouse != "" {
			props["warehouse"] = s.Warehouse
		}
		cat, err := openSQLCatalog(ctx, name, s.URI, props, s.storageAs(identity, true, limit))
		if err != nil {
			return nil, err
		}
		return newSQLCatalog(cat, name, s.URI)
	}
	return nil, fmt.Errorf("catalog type %q is not supported", s.Catalog)
}

// mayAsk checks the catalog's address before anything is sent there. Google's sign-in only goes to Google.
func (s Settings) mayAsk() error {
	at, err := netguard.CheckURL(s.URI)
	if err != nil {
		return err
	}
	if s.Catalog != "biglake" {
		return nil
	}
	host := strings.ToLower(at.Hostname())
	if at.Scheme != "https" || at.User != nil || !strings.HasPrefix(host, "biglake") || !strings.HasSuffix(host, ".googleapis.com") {
		return errors.New("the address of a BigLake catalog must be Google's own")
	}
	if !s.OwnIdentity && s.Properties["gcp.auth.credentials-json"] == "" {
		return errNoKeys
	}
	return nil
}

func restOptions(props iceberg.Properties, identity aws.Config) ([]rest.Option, error) {
	take := func(key string) string {
		v := props[key]
		delete(props, key)
		return v
	}
	var opts []rest.Option
	if v := take("credential"); v != "" {
		opts = append(opts, rest.WithCredential(v))
	}
	if v := take("token"); v != "" {
		opts = append(opts, rest.WithOAuthToken(v))
	}
	if v := take("scope"); v != "" {
		opts = append(opts, rest.WithScope(v))
	}
	if v := take("oauth2-server-uri"); v != "" {
		u, err := url.Parse(v)
		if err != nil {
			return nil, fmt.Errorf("oauth2-server-uri: %w", err)
		}
		opts = append(opts, rest.WithAuthURI(u))
	}
	if signed, region, service := take("rest.sigv4-enabled"), take("rest.signing-region"), take("rest.signing-name"); signed == "true" {
		opts = append(opts, rest.WithSigV4RegionSvc(region, service))
	}
	// Always: a catalog can ask for signed requests by itself, and the signer would then use the identity of the pod.
	opts = append(opts, sigv4.WithAWSConfig(identity))
	return append(opts, rest.WithAdditionalProps(props)), nil
}
