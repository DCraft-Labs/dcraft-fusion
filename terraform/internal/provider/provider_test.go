package provider

import (
	"context"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// Nothing here reaches a network: the sign-in waits until something is needed.
func offline(t *testing.T) *terraform {
	return start(t, m{"url": "https://dcraft.invalid", "user": "u", "password": canary})
}

func TestSecretsInSettingsAreRefusedBeforeAnyPlan(t *testing.T) {
	tf := offline(t)
	for at, settings := range map[string]m{
		"password":       {"host": "h", "password": canary},
		"config.api_key": {"config": m{"api_key": canary}},
		"uri":            {"uri": "postgresql://u:" + canary + "@h/d"},
		"host refers":    {"host": "${DB_HOST}"},
	} {
		_, _, _, _, bad := tf.plan("dcraft_source.a", m{"name": "a", "type": "postgres", "settings": settings})
		if !strings.Contains(bad, at) || !strings.Contains(bad, "secrets") || strings.Contains(bad, canary) {
			t.Errorf("%s: %s", at, strings.ReplaceAll(bad, canary, "THE SECRET"))
		}
	}
	for at, value := range map[string]string{"state": "runing", "mode": "sometimes"} {
		config := m{"name": "a", "source": "b", "destination": "c", "state": "paused"}
		if at == "state" {
			config["state"] = value
		} else {
			config["mode"] = m{"copy": value}
		}
		if _, _, _, _, bad := tf.plan("dcraft_connection.a", config); !strings.Contains(bad, "must be one of") {
			t.Error(at, bad)
		}
	}
}

func TestTheSignInIsChecked(t *testing.T) {
	for _, name := range []string{"DCRAFT_URL", "DCRAFT_USER", "DCRAFT_PASSWORD"} {
		t.Setenv(name, "")
		_ = os.Unsetenv(name)
	}
	server, err := providerserver.NewProtocol6WithError(New("test")())()
	if err != nil {
		t.Fatal(err)
	}
	got, err := server.GetProviderSchema(context.Background(), &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}
	kind, tf := got.Provider.ValueType(), &terraform{t: t}
	for want, config := range map[string]m{
		"The address is missing": {},
		"not encrypted":          {"url": "http://dcraft.example.com", "user": "u", "password": canary},
		"The sign-in is missing": {"url": "https://dcraft.example.com", "user": "u"},
		"must not hold a login":  {"url": "https://u:" + canary + "@dcraft.example.com", "user": "u", "password": "p"},
		"":                       {"url": "http://dcraft.example.com", "user": "u", "password": "p", "insecure": true},
	} {
		res, err := server.ConfigureProvider(context.Background(), &tfprotov6.ConfigureProviderRequest{Config: pack(t, kind, tf.make(config, kind))})
		if err != nil {
			t.Fatal(err)
		}
		if bad := errorsIn(res.Diagnostics); (bad == "") != (want == "") || !strings.Contains(bad, want) || strings.Contains(bad, canary) {
			t.Errorf("want %q", want)
		}
	}
}

func TestValuesComeBackAsTheyWere(t *testing.T) {
	in := map[string]any{"a": "x", "n": int64(5), "f": 1.5, "b": false, "list": []any{"a", int64(1), map[string]any{"k": "v"}}, "empty": []any{}, "deep": map[string]any{"x": map[string]any{}}}
	out, err := settingsOf("x", dynamic(in))
	if err != nil || !reflect.DeepEqual(in, out) {
		t.Fatal(out, err)
	}
	if _, err := settingsOf("x", dynamic(map[string]any{"big": 1e30})); err == nil {
		t.Error("a number that would be changed was taken")
	}
	// Terraform plans with values that are not known yet.
	tf := offline(t)
	kind := tf.schemas["dcraft_source"].ValueType()
	all := attributes(tf.make(m{"name": "a", "type": "postgres"}, kind))
	all["settings"] = tftypes.NewValue(tftypes.Object{AttributeTypes: map[string]tftypes.Type{"host": tftypes.String}},
		map[string]tftypes.Value{"host": tftypes.NewValue(tftypes.String, tftypes.UnknownValue)})
	res, err := tf.server.ValidateResourceConfig(context.Background(), &tfprotov6.ValidateResourceConfigRequest{TypeName: "dcraft_source", Config: pack(t, kind, tftypes.NewValue(kind, all))})
	if err != nil || errorsIn(res.Diagnostics) != "" {
		t.Error(err, errorsIn(res.Diagnostics))
	}
}
