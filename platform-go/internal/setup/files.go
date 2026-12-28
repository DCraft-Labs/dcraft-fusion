package setup

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

func jsonOf(v any) ([]byte, error) { return json.Marshal(v) }

func parse(raw []byte, out any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	return d.Decode(out)
}

var notFile = regexp.MustCompile(`[^\p{L}\p{N}._-]+`)

func fileName(name string) string {
	out := strings.Trim(notFile.ReplaceAllString(name, "-"), "-.")
	if out == "" {
		return "unnamed"
	}
	return out
}

const header = "# Written by dcraft export. Secrets are never written here: ${NAME} is read from the environment variable NAME.\n"

// Write puts an installation into dir. Files that are there already are only replaced with replace.
// It returns the files and the environment variables that they refer to.
func Write(dir string, in *Installation, replace bool) (names, needed []string, err error) {
	files := map[string]any{"modules.yaml": in.Modules, "policies.yaml": in.Policies, "table-rules.yaml": in.TableRules,
		"column-tags.yaml": in.Tags}
	if in.Comparisons != nil {
		files["comparisons.yaml"] = in.Comparisons
	}
	add := func(folder, name string, v any) {
		at := filepath.Join(folder, fileName(name))
		for n, path := 2, at; ; n++ {
			if _, taken := files[path+".yaml"]; !taken {
				files[path+".yaml"] = v
				return
			}
			path = fmt.Sprintf("%s-%d", at, n)
		}
	}
	refer := func(kind string, s System) map[string]any {
		out, _ := referTo(s.Settings, func(p string) string {
			name := VariableName(kind, s.Name, p)
			needed = append(needed, name)
			return name
		}, "").(map[string]any)
		return out
	}
	for _, s := range in.Sources {
		s.Settings = refer(kindSource, s)
		add("sources", s.Name, s)
	}
	for _, s := range in.Destinations {
		s.Settings = refer(kindDestination, s)
		add("destinations", s.Name, s)
	}
	for _, c := range in.Connections {
		add("connections", c.Name, c)
	}
	names = sortedKeys(files)
	slices.Sort(needed)
	if !replace {
		for _, n := range names {
			if _, err := os.Lstat(filepath.Join(dir, n)); err == nil {
				return nil, nil, fmt.Errorf("%s is there already. Use --replace to write it again", filepath.Join(dir, n))
			}
		}
	}
	for _, folder := range []string{"sources", "destinations", "connections"} { // an empty folder says that there are none
		if err := os.MkdirAll(filepath.Join(dir, folder), 0o755); err != nil {
			return nil, nil, err
		}
	}
	for _, n := range names {
		var out bytes.Buffer
		out.WriteString(header)
		e := yaml.NewEncoder(&out)
		e.SetIndent(2)
		if err := e.Encode(files[n]); err != nil {
			return nil, nil, err
		}
		if err := os.WriteFile(filepath.Join(dir, n), out.Bytes(), 0o600); err != nil {
			return nil, nil, err
		}
	}
	return names, needed, nil
}

// Load reads the files of dir. A file with a field that nobody knows is refused, so that a
// spelling mistake does not go unnoticed.
func Load(dir string) (*Installation, error) {
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("%s is not a folder", dir)
	}
	out := &Installation{}
	var faults []error
	fail := func(path string, err error) { faults = append(faults, fmt.Errorf("%s: %w", path, err)) }
	one(dir, "sources", &out.Sources, fail)
	one(dir, "destinations", &out.Destinations, fail)
	one(dir, "connections", &out.Connections, fail)
	list(dir, "modules", &out.Modules, fail)
	list(dir, "policies", &out.Policies, fail)
	list(dir, "table-rules", &out.TableRules, fail)
	list(dir, "column-tags", &out.Tags, fail)
	list(dir, "comparisons", &out.Comparisons, fail)
	if len(faults) == 0 {
		faults = out.faults()
	}
	return out, errors.Join(faults...)
}

func one[T any](dir, folder string, out *[]T, fail func(string, error)) {
	entries, err := os.ReadDir(filepath.Join(dir, folder))
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		fail(folder, err)
		return
	}
	*out = []T{}
	for _, e := range entries {
		if e.IsDir() || !isYAML(e.Name()) {
			continue
		}
		path := filepath.Join(folder, e.Name())
		var v T
		if err := decode(filepath.Join(dir, path), &v); err != nil {
			fail(path, err)
			continue
		}
		*out = append(*out, v)
	}
}

func list[T any](dir, name string, out *[]T, fail func(string, error)) {
	for _, end := range []string{".yaml", ".yml"} {
		path := filepath.Join(dir, name+end)
		if _, err := os.Stat(path); err != nil {
			continue
		}
		*out = []T{}
		if err := decode(path, out); err != nil && !errors.Is(err, io.EOF) {
			fail(name+end, err)
		}
		if *out == nil {
			*out = []T{}
		}
		return
	}
}

func isYAML(name string) bool {
	return !strings.HasPrefix(name, ".") && (strings.HasSuffix(name, ".yaml") || strings.HasSuffix(name, ".yml"))
}

func decode(path string, out any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	d := yaml.NewDecoder(io.LimitReader(f, 16<<20))
	d.KnownFields(true)
	return d.Decode(out)
}

// LoadOne reads a file with one source, destination or connection. The fields say which it is.
func LoadOne(path, kind string) (*Installation, error) {
	out := &Installation{}
	var err error
	switch kind {
	case kindSource, kindDestination:
		var s System
		if err = decode(path, &s); kind == kindSource {
			out.Sources = []System{s}
		} else {
			out.Destinations = []System{s}
		}
	case kindConnection:
		var c Connection
		err = decode(path, &c)
		out.Connections = []Connection{c}
	default:
		return nil, fmt.Errorf("%q is not a kind: source, destination or connection", kind)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return out, errors.Join(out.faults()...)
}

// faults are mistakes that can be seen without asking the installation.
func (in *Installation) faults() (out []error) {
	say := func(format string, args ...any) { out = append(out, fmt.Errorf(format, args...)) }
	for kind, systems := range map[string][]System{kindSource: in.Sources, kindDestination: in.Destinations} {
		seen := map[string]bool{}
		for _, s := range systems {
			if s.Name == "" || s.Type == "" {
				say("a %s has no name or no type", kind)
			}
			if seen[s.Name] {
				say("two files describe the %s %q", kind, s.Name)
			}
			seen[s.Name] = true
		}
	}
	seen := map[string]bool{}
	for _, c := range in.Connections {
		if c.Name == "" || c.Source == "" || c.Destination == "" {
			say("the connection %q needs a name, a source and a destination", c.Name)
		}
		if seen[c.Name] {
			say("two files describe the connection %q", c.Name)
		}
		seen[c.Name] = true
		if !slices.Contains([]string{"", Running, Paused, Draft}, c.State) {
			say("connection %q: the state must be running, paused or draft", c.Name)
		}
		tables := map[string]bool{}
		for _, t := range c.Tables {
			if t.Table == "" {
				say("connection %q: a table has no name", c.Name)
			}
			at := t.Source() + " to " + t.ToSchema + "." + t.ToTable
			if tables[at] {
				say("connection %q: the table %s is there twice", c.Name, t.Source())
			}
			tables[at] = true
		}
	}
	return out
}
