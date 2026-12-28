package shortcut

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Duck runs queries on DuckDB, whose httpserver extension answers in its JSONCompact format.
type Duck struct {
	URL, User, Password string
	Translator          string // address of gateway/queryflux/same_on_duckdb.py
	HTTP                *http.Client
}

// refusal is a reason that will not go away when the query runs again.
type refusal string

func (r refusal) Error() string { return string(r) }

const mostDuck = 64 << 20

// translate gives the text for DuckDB, or says why the query must stay on Trino.
func (d *Duck) translate(ctx context.Context, sql string, careful []string) (text, why string) {
	ctx, end := context.WithTimeout(ctx, planTime)
	defer end()
	body, _ := json.Marshal(map[string]any{"sql": sql, "careful": careful})
	var got struct {
		SQL   string `json:"duckdb_sql"`
		Stays string `json:"stays"`
	}
	raw, err := d.post(ctx, d.Translator, "application/json", body, false)
	if err != nil || json.Unmarshal(raw, &got) != nil || (got.SQL == "" && got.Stays == "") {
		return "", "the translator did not answer"
	}
	return got.SQL, got.Stays
}

// run gives the answer of DuckDB as Trino would write it, for the columns that Trino gives.
func (d *Duck) run(ctx context.Context, sql string, columns json.RawMessage) (*Result, error) {
	var want []struct {
		Name string `json:"name"`
		Type string `json:"type"`
	}
	if json.Unmarshal(columns, &want) != nil || len(want) == 0 {
		return nil, errors.New("the columns are not known yet")
	}
	raw, err := d.post(ctx, strings.TrimSuffix(d.URL, "/")+"/?default_format=JSONCompact", "text/plain", []byte(sql), true)
	if err != nil {
		return nil, err
	}
	var got struct {
		Meta []struct{ Name, Type string } `json:"meta"`
		Data [][]any                       `json:"data"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&got) != nil || got.Meta == nil {
		return nil, errors.New("the answer of DuckDB could not be read")
	}
	if len(got.Meta) != len(want) {
		return nil, refusal("DuckDB gives another number of columns")
	}
	as := make([]func(any) (any, bool), len(want))
	for i, w := range want {
		if as[i] = converter(w.Type, got.Meta[i].Type); as[i] == nil {
			return nil, refusal(fmt.Sprintf("column %d is %s on Trino and %s on DuckDB", i+1, w.Type, strings.ToLower(got.Meta[i].Type)))
		}
	}
	out := &Result{Columns: columns, Rows: make([]json.RawMessage, len(got.Data))}
	for i, row := range got.Data {
		if len(row) != len(want) {
			return nil, errors.New("the answer of DuckDB could not be read")
		}
		for c, v := range row {
			if v == nil {
				continue
			}
			var ok bool
			if row[c], ok = as[c](v); !ok {
				return nil, fmt.Errorf("column %d holds a value that cannot be passed on exactly", c+1)
			}
		}
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(row); err != nil {
			return nil, errors.New("the answer of DuckDB could not be read")
		}
		out.Rows[i] = bytes.TrimSpace(b.Bytes())
	}
	return out, nil
}

// alive reports whether DuckDB and the translator answer.
func (d *Duck) alive(ctx context.Context) error {
	ctx, end := context.WithTimeout(ctx, 5*time.Second)
	defer end()
	if _, why := d.translate(ctx, "SELECT 1 AS one", []string{}); why != "" {
		return errors.New(why)
	}
	_, err := d.post(ctx, strings.TrimSuffix(d.URL, "/")+"/?default_format=JSONCompact", "text/plain", []byte("SELECT 1"), true)
	return err
}

func (d *Duck) post(ctx context.Context, to, kind string, body []byte, login bool) ([]byte, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, to, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("the address is not valid")
	}
	r.Header.Set("Content-Type", kind)
	if login {
		r.SetBasicAuth(d.User, d.Password)
	}
	res, err := d.HTTP.Do(r)
	if err != nil {
		if ctx.Err() != nil {
			return nil, errors.New("DuckDB took too long")
		}
		return nil, errors.New("DuckDB does not answer")
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, mostDuck+1))
	switch {
	case err != nil:
		return nil, errors.New("DuckDB stopped in the middle of its answer")
	case len(raw) > mostDuck:
		return nil, errors.New("the result is too large")
	case res.StatusCode != http.StatusOK: // its text can hold values
		return nil, fmt.Errorf("DuckDB refused the query (%s)", errorKind(raw))
	}
	return raw, nil
}

var kindOfError = regexp.MustCompile(`\b([A-Z][A-Za-z -]{2,30}) Error:`)

func errorKind(raw []byte) string {
	if m := kindOfError.FindSubmatch(raw); m != nil {
		return strings.ToLower(string(m[1])) + " error"
	}
	return "no reason given"
}

var (
	day    = regexp.MustCompile(`^\d{4}-\d\d-\d\d$`)
	moment = regexp.MustCompile(`^(\d{4}-\d\d-\d\d \d\d:\d\d:\d\d)(?:\.(\d{1,6}))?$`)
	sized  = regexp.MustCompile(`^(decimal|timestamp)\((\d+)(?:,\s*(\d+))?\)$`)
)

// converter turns a value of a DuckDB type into what Trino writes for its own type. It is nil
// when the two types do not mean the same.
func converter(trino, duck string) func(any) (any, bool) {
	base, _, _ := strings.Cut(duck, "(")
	whole := map[string]bool{"TINYINT": true, "SMALLINT": true, "INTEGER": true, "BIGINT": true, "HUGEINT": true}[base]
	bits := map[string]int{"tinyint": 8, "smallint": 16, "integer": 32, "bigint": 64}[trino]
	switch {
	case strings.Contains(duck, "["):
		return nil
	case bits > 0 && whole:
		return func(v any) (any, bool) { // a larger sum fails on Trino, so it goes there
			n, err := strconv.ParseInt(fmt.Sprint(v), 10, bits)
			return n, err == nil
		}
	case trino == "boolean" && base == "BOOLEAN":
		return func(v any) (any, bool) { b, ok := v.(bool); return b, ok }
	case trino == "double" && base == "DOUBLE":
		return double
	case (trino == "varchar" || strings.HasPrefix(trino, "varchar(")) && base == "VARCHAR":
		return func(v any) (any, bool) { s, ok := v.(string); return s, ok }
	case trino == "date" && base == "DATE":
		return func(v any) (any, bool) { s, ok := v.(string); return s, ok && day.MatchString(s) }
	}
	m := sized.FindStringSubmatch(strings.ReplaceAll(trino, " ", ""))
	if m == nil {
		return nil
	}
	first, _ := strconv.Atoi(m[2])
	if m[1] == "timestamp" && base == "TIMESTAMP" && first <= 6 {
		return func(v any) (any, bool) { return timestamp(v, first) }
	}
	d := sized.FindStringSubmatch(strings.ToLower(strings.ReplaceAll(duck, " ", "")))
	if m[1] == "decimal" && d != nil && d[1] == "decimal" && d[3] == m[3] {
		scale, _ := strconv.Atoi(m[3])
		return func(v any) (any, bool) { return decimal(v, scale) }
	}
	return nil
}

func double(v any) (any, bool) {
	switch v := v.(type) {
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return nil, false
		}
		return json.RawMessage(floatText(f)), true
	case string:
		text, ok := map[string]string{"nan": "NaN", "inf": "Infinity", "-inf": "-Infinity"}[strings.ToLower(v)]
		return text, ok
	}
	return nil, false
}

// floatText always has a point or an exponent, as Trino writes a double.
func floatText(f float64) string {
	s := strconv.FormatFloat(f, 'g', -1, 64)
	if f == math.Trunc(f) && !strings.ContainsAny(s, ".e") {
		s += ".0"
	}
	return s
}

func timestamp(v any, digits int) (any, bool) {
	s, ok := v.(string)
	m := moment.FindStringSubmatch(s)
	if !ok || m == nil {
		return nil, false
	}
	part := strings.TrimRight(m[2], "0")
	if len(part) > digits {
		return nil, false
	}
	if digits == 0 {
		return m[1], true
	}
	return m[1] + "." + part + strings.Repeat("0", digits-len(part)), true
}

// decimal: the extension writes decimals as floating point numbers, which keep 15 digits.
func decimal(v any, scale int) (any, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return nil, false
	}
	f, err := n.Float64()
	if err != nil || math.IsInf(f, 0) {
		return nil, false
	}
	text := new(big.Float).SetFloat64(f).Text('f', scale)
	digits := strings.TrimLeft(strings.ReplaceAll(strings.TrimPrefix(text, "-"), ".", ""), "0")
	if len(digits) > 15 {
		return nil, false
	}
	if digits == "" { // no minus before a zero
		text = strings.TrimPrefix(text, "-")
	}
	return text, true
}
