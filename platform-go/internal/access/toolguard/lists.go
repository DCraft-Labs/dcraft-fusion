package toolguard

import (
	"regexp"
	"slices"
	"sort"
	"strings"

	"dcraft/platform/internal/access"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/policy"
)

var lists = map[string]struct{ key, name, prefix string }{
	"tools/list":               {"tools", "name", ""},
	"prompts/list":             {"prompts", "name", "prompt:"},
	"resources/list":           {"resources", "uri", "resource:"},
	"resources/templates/list": {"resourceTemplates", "uriTemplate", "resource:"},
	"skills/list":              {"skills", "uri", "resource:"},
}

// filterList hides what the caller may not use. It is a courtesy: the call itself is checked too.
func (g *Guard) filterList(s *policy.State, services []string, method string, callers []access.Caller, result []byte) ([]byte, *Refusal) {
	l, ok := lists[method]
	if !ok {
		return nil, refuse("the method " + method + " is not supported")
	}
	var body map[string]any
	if decode(result, &body) != nil {
		return nil, refuse("the list could not be read")
	}
	items, _ := body[l.key].([]any)
	kept := make([]any, 0, len(items))
	for _, it := range items {
		m, _ := it.(map[string]any)
		name, _ := m[l.name].(string)
		if name != "" && !g.Watch.item(s, method, services, l.name, l.prefix, name, m) {
			continue
		}
		if name != "" && slices.ContainsFunc(candidates(services, name, l.name != "name"), func(c [2]string) bool {
			a := access.DecideAll(g.Engine.Check, contract.Question{Action: "tool", Engine: "mcp:" + c[0],
				Tool: c[0] + "/" + l.prefix + c[1]}, callers, modules...)
			return a.Decision != contract.Deny.String()
		}) {
			kept = append(kept, it)
		}
	}
	if len(kept) == len(items) {
		return nil, nil
	}
	body[l.key] = kept
	return encode(body)
}

// candidates undoes the way the gateway joins server and item names when it serves several
// servers as one: "server_tool", "server+uri", "ui://server+rest", "skill://server/path".
func candidates(services []string, name string, uri bool) [][2]string {
	var out [][2]string
	for _, s := range services {
		if !uri {
			if rest, ok := strings.CutPrefix(name, s+"_"); ok {
				out = append(out, [2]string{s, rest})
			}
			continue
		}
		for _, form := range [][2]string{{s + "+", ""}, {"ui://" + s + "+", "ui://"}, {"skill://" + s + "/", "skill://"}} {
			if rest, ok := strings.CutPrefix(name, form[0]); ok {
				out = append(out, [2]string{s, form[1] + rest})
			}
		}
	}
	if len(services) == 1 || len(out) == 0 {
		for _, s := range services {
			out = append(out, [2]string{s, name})
		}
	}
	return out
}

var (
	dotted    = regexp.MustCompile(`[\pL\pN_$\-]+(?:\.[\pL\pN_$\-]+)+`)
	remarks   = regexp.MustCompile(`(?s)/\*.*?\*/|--[^\n]*`)
	aroundDot = regexp.MustCompile(`\s*\.\s*`)
	source    = regexp.MustCompile(`\b(?:from|join|table|into|update|describe)\s+([\pL\pN_$\-]+)`)
)

// namedTables finds the lake tables a call mentions in its arguments. It is a best effort: a
// tool can read a table without naming it, and then only the tool's own rules and the search
// for personal values apply.
func namedTables(s *policy.State, args map[string]any) []string {
	seen := map[string]bool{}
	note := func(ref string) {
		if _, ok := s.Tables[ref]; ok {
			seen[ref] = true
		}
	}
	bare := func(name string) { // without a schema it can be the table of this name in any schema
		for ref := range s.Tables {
			if strings.HasSuffix(ref, "."+name) {
				seen[ref] = true
			}
		}
	}
	var walk func(key string, v any)
	walk = func(key string, v any) {
		switch x := v.(type) {
		case map[string]any:
			schema, _ := x["schema"].(string)
			table, _ := x["table"].(string)
			note(strings.ToLower(schema + "." + table))
			for k, inner := range x {
				walk(strings.ToLower(k), inner)
			}
		case []any:
			for _, inner := range x {
				walk(key, inner)
			}
		case string:
			// SQL allows quotes, comments and spaces around the dot of a name.
			plain := strings.NewReplacer(`"`, "", "`", "", "[", "", "]", "").Replace(strings.ToLower(x))
			for _, text := range []string{plain, remarks.ReplaceAllString(plain, " ")} {
				text = aroundDot.ReplaceAllString(text, ".")
				for _, m := range dotted.FindAllString(text, -1) {
					parts := strings.Split(m, ".")
					for i := range len(parts) - 1 {
						note(parts[i] + "." + parts[i+1])
					}
				}
				for _, m := range source.FindAllStringSubmatch(text, -1) {
					bare(m[1])
				}
				if strings.Contains(key, "table") || strings.Contains(key, "dataset") {
					bare(strings.TrimSpace(text))
				}
			}
		}
	}
	walk("", map[string]any(args))
	out := make([]string, 0, len(seen))
	for ref := range seen {
		out = append(out, ref)
	}
	sort.Strings(out)
	return out
}
