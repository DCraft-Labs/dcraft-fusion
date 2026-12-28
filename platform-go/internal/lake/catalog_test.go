package lake

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
)

func TestStorageAsRegistersEveryScheme(t *testing.T) {
	names := Settings{}.storageAs(aws.Config{}, true, &area{}).Names()
	for _, want := range []string{"s3", "gs", "abfss", "file"} {
		if !slices.Contains(names, want) {
			t.Errorf("%q is missing in %v", want, names)
		}
	}
}

// Each request must be signed or carry the token of the destination, never of the machine this runs on.
func TestSignIn(t *testing.T) {
	t.Setenv("ALLOWED_INTERNAL_HOSTS", "127.0.0.1")
	t.Setenv("AWS_ACCESS_KEY_ID", "MACHINE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "machine")
	keys := AWS{Region: "eu-west-1", AccessKeyID: "OWNKEY", SecretAccessKey: "own"}
	for _, c := range []struct {
		name, want string
		s          Settings
	}{
		{"s3tables", "Credential=OWNKEY/", Settings{Catalog: "s3tables", AWS: keys, Warehouse: "arn:x", Properties: map[string]string{
			"rest.sigv4-enabled": "true", "rest.signing-region": "eu-west-1", "rest.signing-name": "s3tables"}}},
		{"unity token", "Bearer dapi1", Settings{Catalog: "unity", Warehouse: "main", Properties: map[string]string{"token": "dapi1"}}},
		{"unity client", "Bearer exchanged", Settings{Catalog: "unity", Warehouse: "main", Properties: map[string]string{
			"credential": "id:secret", "scope": "all-apis", "oauth2-server-uri": "SERVER/oidc/v1/token"}}},
		{"polaris", "Bearer exchanged", Settings{Catalog: "polaris", Warehouse: "lake", Properties: map[string]string{
			"credential": "id:secret", "scope": "PRINCIPAL_ROLE:ALL"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var seen []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPost {
					if err := r.ParseForm(); err != nil || r.Form.Get("client_id") != "id" || r.Form.Get("scope") != c.s.Properties["scope"] {
						t.Errorf("token request: %v", r.Form)
					}
					_, _ = w.Write([]byte(`{"access_token":"exchanged","token_type":"bearer","expires_in":3600}`))
					return
				}
				if r.URL.Path == "/v1/config" && r.URL.Query().Get("warehouse") != c.s.Warehouse {
					t.Errorf("asked for warehouse %q", r.URL.Query().Get("warehouse"))
				}
				seen = append(seen, r.Header.Get("Authorization"))
				_, _ = w.Write([]byte(`{"defaults":{},"overrides":{},"namespaces":[]}`))
			}))
			defer srv.Close()
			c.s.URI = srv.URL
			for k, v := range c.s.Properties {
				c.s.Properties[k] = strings.Replace(v, "SERVER", srv.URL, 1)
			}
			cat, err := OpenCatalog(context.Background(), c.s)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := cat.ListNamespaces(context.Background(), nil); err != nil {
				t.Fatal(err)
			}
			for _, got := range seen {
				if !strings.Contains(got, c.want) {
					t.Errorf("signed in with %q, want %q", got, c.want)
				}
				if c.name == "s3tables" && !strings.Contains(got, "/eu-west-1/s3tables/aws4_request") {
					t.Errorf("signed for %q", got)
				}
			}
			if len(seen) < 2 {
				t.Errorf("%d requests", len(seen))
			}
		})
	}
}
