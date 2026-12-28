// Package vectors is what the vector stores have in common: cutting text into pieces, asking for
// embeddings, copying rights onto the pieces, and removing people. A store only keeps and finds
// (Store in store.go); everything that decides is here.
package vectors

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"dcraft/platform/internal/connect"
)

// Who may see a piece comes from one of these.
const (
	RightsAccess   = "access"   // the table "access" of an app source: one row per document, with two lists
	RightsTable    = "table"    // a second table with one row per document and grantee
	RightsColumn   = "column"   // a column of the document's own row
	RightsEveryone = "everyone" // a person decided that all documents are public
)

// Anyone is the entry in the list of rights that means "everybody".
const Anyone = "anyone"

// Config is what a person chose, apart from the login of the store.
type Config struct {
	Text   lists // the columns that hold text, per table
	Keep   lists // the columns kept next to each piece; empty keeps all others
	Filter []string
	Size   int // characters per piece
	Lap    int // characters that two pieces share

	Rights       string
	RightsTable  string   // for RightsAccess and RightsTable
	Documents    string   // the table whose documents the rights are about
	DocumentKey  []string // columns of the rights table with the key of the document
	Grantee      string   // column with the person, group or domain
	GranteeType  string   // column that says which of them it is; may be empty
	RightsColumn string
	Principals   string // for RightsAccess: the table that says who belongs to which group

	Replace []string // kinds of personal values that are taken out of the text
	Hold    bool     // look for hidden instructions, see held.go
	Allowed []string // sums of texts that a person let through
	Copy    string   // part of the names in the store; empty for the first copy, see copies.go
	Reading bool     // opened by the search, which never writes

	Model  string
	Dims   int
	Metric string   // cosine, dot or l2
	Forms  []string // languages whose word forms are brought together; empty: words only as they are written
}

var copyName = regexp.MustCompile(`^[a-z0-9]{0,16}$`)

// lists holds column names per table. The entry "" counts for every table without its own.
type lists map[string][]string

func (l lists) of(t *connect.Target) (columns []string, named bool) {
	for _, name := range []string{strings.ToLower(t.Schema + "." + t.Name), strings.ToLower(t.Name)} {
		if c, ok := l[name]; ok {
			return c, true
		}
	}
	return l[""], false
}

// parseLists reads "title, body" (every table) or "drive.files: title, body" (one table), one per line.
func parseLists(text string) lists {
	out := lists{}
	for _, line := range strings.Split(text, "\n") {
		table, columns, one := strings.Cut(line, ":")
		if !one {
			table, columns = "", line
		}
		if c := split(columns); len(c) > 0 {
			name := strings.ToLower(strings.TrimSpace(table))
			out[name] = append(out[name], c...)
		}
	}
	return out
}

func split(text string) (out []string) {
	for _, v := range strings.Split(text, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func replaced(s connect.Settings) []string { return split(strings.ToLower(s.Str("replace_personal"))) }

func readConfig(s connect.Settings) (Config, error) {
	c := Config{Text: parseLists(s.Str("text_columns")), Keep: parseLists(s.Str("keep_columns")), Filter: split(s.Str("filter_columns")),
		Size: s.Int("piece_size", 1500), Lap: s.Int("piece_overlap", 200),
		Rights: s.Str("rights"), RightsTable: s.Str("rights_table"), Documents: s.Str("rights_documents_table"),
		DocumentKey: split(s.Str("rights_document_columns")), Grantee: s.Str("rights_grantee_column"),
		GranteeType: s.Str("rights_type_column"), RightsColumn: s.Str("rights_column"),
		Model: s.Str("embed_model"), Dims: s.Int("embed_dimensions", 0), Metric: s.Str("metric")}
	if c.Rights == "" {
		c.Rights = RightsAccess
	}
	if c.Rights == RightsAccess {
		if c.RightsTable = s.Str("access_table"); c.RightsTable == "" {
			c.RightsTable = "access"
		}
		if c.Principals = s.Str("principals_table"); c.Principals == "" {
			c.Principals = "principals"
		}
	}
	if c.Metric == "" {
		c.Metric = "cosine"
	}
	bad := func(text string, a ...any) (Config, error) { return c, connect.Fatal(fmt.Errorf(text, a...)) }
	if err := s.Need("text_columns", "embed_url", "embed_model", "embed_dimensions"); err != nil {
		return c, err
	}
	if len(c.Text) == 0 {
		return bad("no text column is named")
	}
	if c.Size < 100 || c.Size > 20_000 {
		return bad("a piece must have between 100 and 20000 characters")
	}
	if c.Lap < 0 || c.Lap > c.Size/2 {
		return bad("pieces can share at most half of their length")
	}
	if c.Dims < 1 || c.Dims > 16_000 {
		return bad("the number of dimensions must be between 1 and 16000")
	}
	if c.Metric != "cosine" && c.Metric != "dot" && c.Metric != "l2" {
		return bad("the distance must be cosine, dot or l2")
	}
	for _, kind := range replaced(s) {
		if !slices.Contains(Replaceable, kind) {
			return bad("%s cannot be found in texts. Possible are: %s", clip(kind, 50), strings.Join(Replaceable, ", "))
		}
		c.Replace = append(c.Replace, kind)
	}
	if c.Hold = s.Bool("hold_instructions", false); c.Hold {
		c.Allowed = split(s.Str("instructions_allowed"))
	}
	if forms := strings.ToLower(s.Str("word_forms")); forms != "" {
		for _, l := range Languages { // always in the same order
			if slices.Contains(strings.Fields(forms), l) {
				c.Forms = append(c.Forms, l)
			}
		}
		if len(c.Forms) == 0 {
			return bad("word forms are known for: %s", strings.Join(Languages, ", "))
		}
	}
	if c.Copy = s.Str("copy"); !copyName.MatchString(c.Copy) {
		return bad("the name of a copy can have up to 16 small letters and digits")
	}
	switch c.Rights {
	case RightsAccess:
	case RightsTable:
		if err := s.Need("rights_table", "rights_documents_table", "rights_document_columns", "rights_grantee_column"); err != nil {
			return c, err
		}
	case RightsColumn:
		return c, s.Need("rights_column")
	case RightsEveryone:
	default:
		return bad("rights must come from an app source, a table, a column, or be for everyone")
	}
	return c, nil
}

// is tells whether a table is the one a person named, with or without its schema.
func is(t *connect.Target, name string) bool {
	return name != "" && (strings.EqualFold(name, t.Name) || strings.EqualFold(name, t.Schema+"."+t.Name))
}

// part finds the columns of a table by name.
func part(t *connect.Target, names []string) (found []int, missing []string) {
	for _, n := range names {
		at := column(t, n)
		if at < 0 {
			missing = append(missing, n)
			continue
		}
		found = append(found, at)
	}
	return found, missing
}

func column(t *connect.Target, name string) int {
	for i, c := range t.Columns {
		if strings.EqualFold(c.Name, name) {
			return i
		}
	}
	return -1
}

var errNoText = errors.New("it has no text column and is not the table with the rights. Name its text column in the destination, or take the table out of the connection")
