package setup

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

const hidden = "********" // what the API shows instead of a secret

var (
	reference = regexp.MustCompile(`^\$\{([A-Za-z_][A-Za-z0-9_]*)\}$`)
	secretKey = regexp.MustCompile(`(?i)(password|passwd|passphrase|secret|token|private_key|api_key|account_key|client_key|credential|sasl_jaas)`)
	// Names that match but hold no secret.
	openKey  = regexp.MustCompile(`(?i)(_url|_uri|_header|_name|_type|_seconds|_requests|_per_minute|_secret_name|max_tokens)$`)
	loginURL = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*://[^/?#\s]*:[^/?#\s]*@`)
	notName  = regexp.MustCompile(`[^A-Z0-9]+`)
)

func isHidden(v any) bool {
	s, ok := v.(string)
	return ok && (strings.Contains(s, hidden) || s == "***")
}

func isReference(v any) bool {
	s, ok := v.(string)
	return ok && reference.MatchString(s)
}

// VariableName is where the secret at path of a system is expected.
func VariableName(kind, name, path string) string {
	return "DCRAFT_" + strings.Trim(notName.ReplaceAllString(strings.ToUpper(kind+"_"+name+"_"+path), "_"), "_")
}

// referTo replaces every hidden value by a reference.
func referTo(v any, name func(path string) string, path string) any {
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, one := range v {
			out[k] = referTo(one, name, join(path, k))
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, one := range v {
			out[i] = referTo(one, name, fmt.Sprintf("%s_%d", path, i+1))
		}
		return out
	}
	if isHidden(v) || isSecret(path, v) {
		return "${" + name(path) + "}"
	}
	return v
}

// isSecret recognises a secret by the name of its setting or by its form.
func isSecret(path string, v any) bool {
	s, ok := v.(string)
	if !ok || s == "" || isReference(v) {
		return false
	}
	last := path[strings.LastIndex(path, ".")+1:]
	return secretKey.MatchString(last) && !openKey.MatchString(last) || loginURL.MatchString(s) || strings.Contains(s, "PRIVATE KEY-----")
}

// resolver puts the values of environment variables where the files refer to them.
type resolver struct {
	env     func(string) (string, bool)
	missing map[string]bool
}

func (r *resolver) value(v any) any {
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, one := range v {
			out[k] = r.value(one)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, one := range v {
			out[i] = r.value(one)
		}
		return out
	case string:
		m := reference.FindStringSubmatch(v)
		if m == nil {
			return v
		}
		if r.env == nil { // only a comparison: the value does not matter
			return v
		}
		got, ok := r.env(m[1])
		if !ok || got == "" {
			r.missing[m[1]] = true
			return nil
		}
		return got
	}
	return v
}

func (r *resolver) err() error {
	if len(r.missing) == 0 {
		return nil
	}
	names := make([]string, 0, len(r.missing))
	for n := range r.missing {
		names = append(names, n)
	}
	sort.Strings(names)
	return fmt.Errorf("these environment variables are not set, or empty: %s", strings.Join(names, ", "))
}

// clearSecret finds a secret that somebody wrote into a file. secret holds the setting names that
// the installation says are secret. The value is never part of the answer.
func clearSecret(v any, secret map[string]bool, path string) string {
	switch v := v.(type) {
	case map[string]any:
		for _, k := range sortedKeys(v) {
			if at := clearSecret(v[k], secret, join(path, k)); at != "" {
				return at
			}
		}
	case []any:
		for i, one := range v {
			if at := clearSecret(one, secret, fmt.Sprintf("%s[%d]", path, i)); at != "" {
				return at
			}
		}
	case string:
		if v != "" && !isReference(v) && (secret[path] || isSecret(path, v)) {
			return path
		}
	}
	return ""
}

func join(path, k string) string {
	if path == "" {
		return k
	}
	return path + "." + k
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// plain gives every value the form it has after a trip through JSON, so that values of a file and
// of the API can be compared. Numbers keep their digits.
func plain(v any) any {
	raw, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	if parse(raw, &out) != nil {
		return v
	}
	return numbers(out)
}

func numbers(v any) any {
	switch v := v.(type) {
	case map[string]any:
		for k, one := range v {
			v[k] = numbers(one)
		}
	case []any:
		for i, one := range v {
			v[i] = numbers(one)
		}
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return n
		}
		if f, err := v.Float64(); err == nil {
			return f
		}
		return v.String()
	}
	return v
}

func plainMap(v map[string]any) map[string]any {
	out, _ := plain(v).(map[string]any)
	return out
}
