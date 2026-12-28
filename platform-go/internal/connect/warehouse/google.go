package warehouse

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
)

// GoogleKey checks where the credentials of Google Cloud would be sent. Without it, a made-up file could make this
// service send its own files or keys to somebody else.
func GoogleKey(raw []byte, kind string) error {
	var c struct {
		Type          string `json:"type"`
		TokenURI      string `json:"token_uri"`
		TokenURL      string `json:"token_url"`
		Impersonation string `json:"service_account_impersonation_url"`
		Source        map[string]json.RawMessage
	}
	var all map[string]json.RawMessage
	if json.Unmarshal(raw, &c) != nil || json.Unmarshal(raw, &all) != nil {
		return errors.New("the credentials are not the JSON file from Google Cloud")
	}
	if c.Type != kind {
		return fmt.Errorf("the credentials must be of the type %s", kind)
	}
	if kind == "service_account" {
		if c.TokenURI != "" && !google(c.TokenURI, "oauth2.googleapis.com") {
			return errors.New("the token_uri of the service account key is not an address of Google")
		}
		return nil
	}
	if !google(c.TokenURL, "sts.googleapis.com") || c.Impersonation != "" && !google(c.Impersonation, "iamcredentials.googleapis.com") {
		return errors.New("the workload identity file names an address that is not from Google")
	}
	if json.Unmarshal(all["credential_source"], &c.Source) != nil || c.Source == nil {
		return errors.New("the workload identity file has no credential_source")
	}
	for name, v := range c.Source {
		var text string
		_ = json.Unmarshal(v, &text)
		switch name {
		case "format", "headers", "environment_id":
		case "file":
			if !slices.Contains(strings.Split(os.Getenv("CONNECT_IDENTITY_FILES"), ","), text) || text == "" {
				return errors.New("the workload identity file reads a file of this service, which its operator has not allowed (CONNECT_IDENTITY_FILES)")
			}
		case "regional_cred_verification_url":
			if !verification.MatchString(text) {
				return fmt.Errorf("the %s in credential_source is not the address of AWS", name)
			}
		case "url", "region_url", "imdsv2_session_token_url":
			u, err := url.Parse(text)
			if err != nil || u.User != nil || u.Host != "169.254.169.254" && u.Host != "[fd00:ec2::254]" {
				return fmt.Errorf("the %s in credential_source may only be a metadata address of the cloud", name)
			}
		default:
			return fmt.Errorf("credential_source with %q cannot be used here", name)
		}
	}
	return nil
}

// verification is where AWS says who somebody is. Google puts the region in.
var verification = regexp.MustCompile(`^https://sts(\.(\{region\}|[a-z0-9-]+))?\.amazonaws\.com/?\?Action=GetCallerIdentity&Version=2011-06-15$`)

func google(address, host string) bool {
	u, err := url.Parse(address)
	return err == nil && u.Scheme == "https" && u.User == nil && u.Host == host
}
