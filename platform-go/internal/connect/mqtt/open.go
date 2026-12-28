package mqtt

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/files/shape"
	"dcraft/platform/internal/connect/kafka"
)

const (
	tableSchema = "mqtt"
	colTopic    = "_topic"
	colReceived = "_received"
	colSeq      = "_seq"
	colValue    = "value" // of a message that is not a JSON object
)

func init() { connect.RegisterSource("mqtt", open) }

// topic is one table: the messages whose topic fits the filter.
type topic struct {
	name   string
	filter string   // as the broker is asked: {names} are +
	levels []string // of the filter as entered
}

type source struct {
	login    login
	topics   []topic
	keys     map[string][]string
	times    map[string]string // table: the field that says when a value was measured
	skipBad  bool
	rows     *kafka.Messages
	discover time.Duration // how long Discover listens
}

func open(ctx context.Context, set connect.Settings) (connect.Source, error) {
	s, err := parse(set)
	if err != nil {
		return nil, connect.Fatal(err)
	}
	host, port, _ := net.SplitHostPort(s.login.address)
	number, _ := strconv.Atoi(port)
	if err := connect.Reachable(ctx, host, number); err != nil {
		return nil, err
	}
	return s, nil
}

func parse(set connect.Settings) (*source, error) {
	if err := set.Need("host", "topics"); err != nil {
		return nil, err
	}
	secure := set.Bool("tls", true)
	port := set.Int("port", 0)
	if port == 0 {
		if port = 1883; secure {
			port = 8883
		}
	}
	if port < 1 || port > 65535 {
		return nil, errors.New("the port must be between 1 and 65535")
	}
	s := &source{discover: 3 * time.Second, times: map[string]string{}, skipBad: set.Str("bad_messages") == "warn and skip"}
	s.login = login{address: net.JoinHostPort(set.Str("host"), strconv.Itoa(port)), v5: set.Str("version") != "3.1.1",
		username: set.Str("username"), keepSeconds: uint32(min(max(set.Int("keep_hours", 24), 0), 24*30)) * 3600}
	s.login.password, _ = set["password"].(string)
	if s.login.password != "" && s.login.username == "" && !s.login.v5 {
		return nil, errors.New("MQTT 3.1.1 allows a password only together with a user name")
	}
	if secure {
		cfg := &tls.Config{ServerName: set.Str("host"), MinVersion: tls.VersionTLS12}
		if ca := set.Str("ca_certificate"); ca != "" {
			cfg.RootCAs = x509.NewCertPool()
			if !cfg.RootCAs.AppendCertsFromPEM([]byte(ca)) {
				return nil, errors.New("the CA certificate is not in PEM form")
			}
		}
		cert, key := set.Str("client_certificate"), set.Str("client_key")
		if cert != "" || key != "" {
			pair, err := tls.X509KeyPair([]byte(cert), []byte(key))
			if err != nil {
				return nil, errors.New("the client certificate and its key do not fit together")
			}
			cfg.Certificates = []tls.Certificate{pair}
		}
		s.login.tls = cfg
	}

	names, filters, err := shape.Lines("Topics", set.Str("topics"), "=")
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		t, err := topicOf(name, filters[name])
		if err != nil {
			return nil, err
		}
		for _, other := range s.topics {
			if overlap(t.levels, other.levels) {
				return nil, fmt.Errorf("the topics of %s and %s overlap: a message could belong to both. Make them distinct", other.name, t.name)
			}
		}
		s.topics = append(s.topics, t)
	}
	if len(s.topics) == 0 {
		return nil, errors.New("enter at least one table, such as: temperatures = plant/+/temperature")
	}
	if s.keys, err = shape.Keys("Key fields", set.Str("key_fields")); err != nil {
		return nil, err
	}
	if text := set.Str("time_fields"); text != "" {
		_, fields, err := shape.Lines("Time fields", text, ":")
		if err != nil {
			return nil, err
		}
		s.times = fields
	}
	for name := range s.keys {
		if _, ok := filters[name]; !ok {
			return nil, fmt.Errorf("\"Key fields\" names %s, which is not a table of Topics", name)
		}
	}
	for name, field := range s.times {
		if len(s.keys[name]) == 0 {
			return nil, fmt.Errorf("a time field (%s of %s) only helps a table with key fields: without them every message is a row of its own", field, name)
		}
	}
	for name, keys := range s.keys {
		if slices.Contains(keys, colReceived) || slices.Contains(keys, colSeq) {
			return nil, fmt.Errorf("the key fields of %s: the time of receipt cannot be a key, because a message that is sent again gets another one", name)
		}
	}
	s.login.clientID = set.Str("client_id") // empty: one is made and kept, see Read
	s.rows = kafka.NewMessages(kafka.Format{PerMessage: true, KeyFields: s.keys,
		Position: []connect.Column{{Name: colReceived, Type: connect.Timestamptz}, {Name: colSeq, Type: connect.Long}}})
	return s, nil
}

func topicOf(name, filter string) (topic, error) {
	t := topic{name: name, levels: strings.Split(filter, "/")}
	asked := make([]string, len(t.levels))
	seen := map[string]bool{colTopic: true, colReceived: true, colSeq: true, colValue: true}
	for i, level := range t.levels {
		switch column, named := strings.CutPrefix(level, "{"); {
		case named && strings.HasSuffix(column, "}"):
			column = strings.TrimSuffix(column, "}")
			if column == "" || strings.ContainsAny(column, "{}+#") || seen[column] {
				return t, fmt.Errorf("the topic of %s: {%s} is not a usable column name", name, column)
			}
			seen[column], asked[i] = true, "+"
		case level == "#" && i == len(t.levels)-1, level == "+":
			asked[i] = level
		case strings.ContainsAny(level, "+#{}"):
			return t, fmt.Errorf("the topic of %s: + and {name} stand for a whole level, and # only for the end", name)
		default:
			asked[i] = level
		}
	}
	t.filter = strings.Join(asked, "/")
	if strings.HasPrefix(t.filter, "$share/") {
		return t, fmt.Errorf("the topic of %s: shared subscriptions are not supported", name)
	}
	return t, nil
}

func wild(level string) bool { return level == "+" || strings.HasPrefix(level, "{") }

// overlap says whether some topic fits both filters.
func overlap(a, b []string) bool {
	for i := 0; ; i++ {
		switch {
		case i < len(a) && a[i] == "#", i < len(b) && b[i] == "#":
			return true
		case i == len(a) || i == len(b):
			return len(a) == len(b)
		case !wild(a[i]) && !wild(b[i]) && a[i] != b[i]:
			return false
		}
	}
}

// fits returns the values of the named levels when name is a topic of this table.
func (t topic) fits(name string) (map[string]string, bool) {
	levels := strings.Split(name, "/")
	var named map[string]string
	for i, want := range t.levels {
		if want == "#" {
			// $SYS and other topics of the broker are only given to those who name them.
			return named, i > 0 || !strings.HasPrefix(name, "$")
		}
		if i >= len(levels) || !wild(want) && want != levels[i] || i == 0 && wild(want) && strings.HasPrefix(name, "$") {
			return nil, false
		}
		if column, ok := strings.CutPrefix(want, "{"); ok {
			if named == nil {
				named = map[string]string{}
			}
			named[strings.TrimSuffix(column, "}")] = levels[i]
		}
	}
	return named, len(levels) == len(t.levels)
}

func (s *source) Close() error { return nil }

func randomHex(bytes int) string {
	random := make([]byte, bytes)
	_, _ = rand.Read(random)
	return hex.EncodeToString(random)
}

// aside is a login that does not disturb the one that reads: its own name, and nothing kept.
func (s *source) aside() login {
	l := s.login
	l.clientID, l.clean, l.keepSeconds = "fusionx"+randomHex(7), true, 0
	return l
}

func (s *source) filters() []string {
	out := make([]string, len(s.topics))
	for i, t := range s.topics {
		out[i] = t.filter
	}
	return out
}

func (s *source) Check(ctx context.Context) error {
	c, err := dial(ctx, s.aside())
	if err != nil {
		return err
	}
	defer c.close()
	return c.subscribe(ctx, s.filters())
}

// Discover listens for a few seconds. Retained messages come at once; other tables get their
// columns with their first message.
func (s *source) Discover(ctx context.Context) ([]connect.Table, error) {
	c, err := dial(ctx, s.aside())
	if err != nil {
		return nil, err
	}
	defer c.close()
	if err := c.subscribe(ctx, s.filters()); err != nil {
		return nil, err
	}
	first := map[string][]kafka.Message{}
	listen := time.After(s.discover)
collect:
	for n := 0; n < 1000; n++ {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-c.done:
			return nil, c.err
		case <-listen:
			break collect
		case m := <-c.in:
			if m.id != 0 {
				if err := c.confirm([]uint16{m.id}); err != nil {
					return nil, err
				}
			}
			for _, t := range s.topics {
				if one, ok, err := s.message(t, m, time.Now(), int64(n)); ok && err == nil && len(first[t.name]) < 100 {
					first[t.name] = append(first[t.name], one.Message)
				}
			}
		}
	}
	out := make([]connect.Table, 0, len(s.topics))
	for _, t := range s.topics {
		var table *kafka.Table
		if len(first[t.name]) > 0 {
			if table, err = s.rows.Lay(ctx, t.name, first[t.name]); err != nil {
				return nil, err
			}
		}
		if table == nil || len(table.Columns) == 0 {
			fresh := s.table(t)
			table = &fresh
		}
		found := table.Schema(tableSchema, t.name)
		out = append(out, s.completed(t, found))
	}
	return out, nil
}

// table is what is known of a table before its first message.
func (s *source) table(t topic) kafka.Table {
	var out kafka.Table
	out.Columns = []connect.Column{{Name: colTopic, Type: connect.String}, {Name: colReceived, Type: connect.Timestamptz}}
	return out
}

// completed adds the columns that every row of a table has, and its keys.
func (s *source) completed(t topic, found connect.Table) connect.Table {
	have := map[string]bool{}
	for _, c := range found.Columns {
		have[c.Name] = true
	}
	keys := s.keys[t.name]
	if len(keys) == 0 {
		keys = []string{colReceived, colSeq}
	}
	add := []string{colTopic, colReceived}
	add = append(add, keys...)
	for _, level := range t.levels {
		if column, ok := strings.CutPrefix(level, "{"); ok {
			add = append(add, strings.TrimSuffix(column, "}"))
		}
	}
	for _, name := range add {
		if !have[name] {
			kind := connect.String
			switch name {
			case colReceived:
				kind = connect.Timestamptz
			case colSeq:
				kind = connect.Long
			}
			found.Columns, have[name] = append(found.Columns, connect.Column{Name: name, Type: kind}), true
		}
	}
	found.Keys = keys
	return found
}
