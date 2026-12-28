package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSettingsFromTheControlPlane(t *testing.T) {
	answer := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(answer)) }))
	defer srv.Close()
	for k, v := range map[string]string{"CONTROL_PLANE_URL": srv.URL, "WORKER_SHARED_SECRET": "x", "S3_ENDPOINT": "http://minio:9000",
		"S3_ACCESS_KEY": "ours", "S3_SECRET_KEY": "s", "CATALOG_URI": "http://nessie/iceberg/"} {
		t.Setenv(k, v)
	}
	for _, c := range []struct {
		name, answer, key string
		warned            bool
	}{
		{"the catalog gives access", `{"catalog":"unity","own_storage":true,"properties":{"token":"x"}}`, "", false},
		{"only path style", `{"catalog":"nessie","uri":"http://nessie/iceberg/main/","properties":{"s3.force-virtual-addressing":"false"}}`, "ours", false},
		{"another address without keys", `{"catalog":"nessie","uri":"http://nessie/iceberg/main/","properties":{"s3.endpoint":"http://other:9000"}}`, "", true},
		{"another catalog", `{"catalog":"nessie","uri":"http://nessie.example.com/iceberg/main/"}`, "", true},
	} {
		answer = c.answer
		s, err := loadSettings(context.Background(), Config{}, newControlPlane(), "c")
		if err != nil || s.Properties["s3.access-key-id"] != c.key || (s.Warning != "") != c.warned {
			t.Errorf("%s: %v, key %q, warning %q", c.name, err, s.Properties["s3.access-key-id"], s.Warning)
		}
	}
	if s, err := loadSettings(context.Background(), Config{CatalogURI: "http://nessie/iceberg/"}, nil, "c"); err != nil || s.Properties["s3.access-key-id"] != "ours" || s.URI == "" {
		t.Errorf("without a control plane: %v %v", err, s)
	}
}
