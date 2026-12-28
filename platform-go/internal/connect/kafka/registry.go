package kafka

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/twmb/avro"
	"github.com/twmb/franz-go/pkg/sr"
	"google.golang.org/protobuf/reflect/protoreflect"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/files/shape"
)

func stringsReader(s string) io.Reader { return strings.NewReader(s) }

// registry fetches schemas by the number at the start of a message, and keeps them.
type registry struct {
	client *sr.Client
	mu     sync.Mutex // messages are decoded on several processors
	known  map[int]*written
	header sr.ConfluentHeader
}

// written is one schema with which messages were written.
type written struct {
	kind  sr.SchemaType
	avro  *avro.Schema
	node  *node
	file  protoreflect.FileDescriptor
	nodes map[protoreflect.FullName]*node
}

func openRegistry(o *options) (*registry, error) {
	if o.registry == "" {
		return nil, nil
	}
	client, tr := connect.HTTP(20 * time.Second)
	tr.TLSClientConfig = o.registryTLS
	opts := []sr.ClientOpt{sr.URLs(shape.Names(o.registry)...), sr.UserAgent("connect"),
		sr.HTTPClient(client)}
	if o.registryUser != "" {
		opts = append(opts, sr.BasicAuth(o.registryUser, o.registryPassword))
	}
	c, err := sr.NewClient(opts...)
	if err != nil {
		return nil, connect.Fatal(errors.New("the address of the schema registry is not valid"))
	}
	return &registry{client: c, known: map[int]*written{}}, nil
}

func (r *registry) check(ctx context.Context) error {
	if r == nil {
		return nil
	}
	if _, err := r.client.Subjects(ctx); err != nil {
		return registryError("list its subjects", err)
	}
	return nil
}

func registryError(doing string, err error) error {
	var res *sr.ResponseError
	if errors.As(err, &res) {
		switch res.StatusCode {
		case http.StatusUnauthorized:
			return connect.Fatal(errors.New("the schema registry refused the user name or password"))
		case http.StatusForbidden:
			return connect.Fatal(fmt.Errorf("the schema registry does not allow this user to %s", doing))
		}
		return fmt.Errorf("the schema registry could not %s: status %d, code %d", doing, res.StatusCode, res.ErrorCode)
	}
	return fmt.Errorf("the schema registry cannot be reached: %w", err)
}

// framed tells whether a message starts with the number of a schema.
func framed(raw []byte) bool { return len(raw) >= 5 && raw[0] == 0 }

func (r *registry) decode(ctx context.Context, raw []byte) (doc, error) {
	id, rest, err := r.header.DecodeID(raw)
	if err != nil {
		return doc{}, connect.Fatal(errors.New("its schema number cannot be read"))
	}
	w, err := r.schema(ctx, id)
	if err != nil {
		return doc{}, err
	}
	switch w.kind {
	case sr.TypeJSON:
		return jsonDoc(rest)
	case sr.TypeProtobuf:
		index, body, err := r.header.DecodeIndex(rest, 64)
		if err != nil {
			return doc{}, connect.Fatal(errors.New("its Protobuf message number cannot be read"))
		}
		m, err := pickMessage(w.file, index)
		if err != nil {
			return doc{}, connect.Fatal(err)
		}
		row, err := readProto(body, m)
		if err != nil {
			return doc{}, connect.Fatal(err)
		}
		r.mu.Lock()
		n := w.nodes[m.FullName()]
		if n == nil {
			n = protoShape(m)
			w.nodes[m.FullName()] = n
		}
		r.mu.Unlock()
		return doc{v: row, n: n}, nil
	}
	var v any
	left, err := w.avro.Decode(rest, &v)
	if err != nil || len(left) > 0 {
		return doc{}, connect.Fatal(fmt.Errorf("it does not match its Avro schema %d", id))
	}
	return doc{v: w.node.write(v), n: w.node}, nil
}

// schema returns the one with this number. Others wait while it is fetched, so that it is asked for once.
func (r *registry) schema(ctx context.Context, id int) (*written, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	w := r.known[id]
	if w == nil {
		var err error
		if w, err = r.fetch(ctx, id); err != nil {
			return nil, err
		}
		r.known[id] = w
	}
	return w, nil
}

func (r *registry) fetch(ctx context.Context, id int) (*written, error) {
	s, err := r.client.SchemaByID(ctx, id)
	if err != nil {
		return nil, registryError(fmt.Sprintf("read schema %d", id), err)
	}
	w := &written{kind: s.Type, nodes: map[protoreflect.FullName]*node{}}
	switch s.Type {
	case sr.TypeJSON:
		return w, nil
	case sr.TypeProtobuf:
		files := map[string]string{}
		if err := r.references(ctx, s, 0, map[string]bool{}, func(name, text string) error { files[name] = text; return nil }); err != nil {
			return nil, err
		}
		file, err := compileProto(ctx, s.Schema, files)
		if err != nil {
			return nil, connect.Fatal(err)
		}
		w.file = file
		return w, nil
	case sr.TypeAvro:
		var cache avro.SchemaCache
		lax := avro.WithLaxNames(nil)
		shapes := &avroShape{known: map[string]*node{}}
		err := r.references(ctx, s, 0, map[string]bool{}, func(name, text string) error {
			one, err := cache.Parse(text, lax)
			if err != nil {
				return connect.Fatal(fmt.Errorf("the Avro schema %s cannot be read: %w", name, err))
			}
			root := one.Root()
			shapes.of(root, root.Namespace)
			return nil
		})
		if err != nil {
			return nil, err
		}
		if w.avro, err = cache.Parse(s.Schema, lax); err != nil {
			return nil, connect.Fatal(fmt.Errorf("the Avro schema %d cannot be read: %w", id, err))
		}
		root := w.avro.Root()
		w.node = shapes.of(root, root.Namespace)
		return w, nil
	}
	return nil, connect.Fatal(fmt.Errorf("schema %d has a type this version cannot read", id))
}

// references calls take for every schema that s needs, deepest first.
func (r *registry) references(ctx context.Context, s sr.Schema, depth int, done map[string]bool, take func(name, text string) error) error {
	if depth > 20 {
		return connect.Fatal(errors.New("the schema refers to others more than 20 levels deep"))
	}
	for _, ref := range s.References {
		if done[ref.Name] {
			continue
		}
		done[ref.Name] = true
		one, err := r.client.SchemaByVersion(ctx, ref.Subject, ref.Version)
		if err != nil {
			return registryError("read the schema "+ref.Subject, err)
		}
		if err := r.references(ctx, one.Schema, depth+1, done, take); err != nil {
			return err
		}
		if err := take(ref.Name, one.Schema.Schema); err != nil {
			return err
		}
	}
	return nil
}

// doc is a decoded key or value. n is nil when nothing but the value itself tells its type.
type doc struct {
	v   any
	n   *node
	raw []byte   // of schemaless JSON, to find the order of the fields
	at  []string // where v is inside raw
}

func (d doc) object() (map[string]any, bool) { m, ok := d.v.(map[string]any); return m, ok }

func (d doc) field(name string) doc {
	m, _ := d.object()
	return doc{v: m[name], n: d.n.field(name), raw: d.raw, at: append(d.at[:len(d.at):len(d.at)], name)}
}

// columns are those the schema names, or those that the value shows.
func (d doc) columns() []connect.Column {
	m, ok := d.object()
	if !ok {
		return nil
	}
	if d.n != nil && len(d.n.fields) > 0 {
		out := make([]connect.Column, len(d.n.fields))
		for i, f := range d.n.fields {
			out[i] = f.col
		}
		return out
	}
	var g shape.Guess
	g.Add(m, shape.Fields(d.raw, d.at...))
	return g.Columns()
}

// jsonDoc reads JSON, with or without the schema that Kafka Connect can put around it.
func jsonDoc(raw []byte) (doc, error) {
	v, err := shape.Value(raw)
	if err != nil {
		return doc{}, connect.Fatal(err)
	}
	m, ok := v.(map[string]any)
	if !ok {
		return doc{v: v, raw: raw}, nil
	}
	payload, has := m["payload"]
	about, hasSchema := m["schema"]
	if !has || !hasSchema || len(m) != 2 {
		return doc{v: v, raw: raw}, nil
	}
	if about == nil {
		return doc{v: payload, raw: raw, at: []string{"payload"}}, nil
	}
	var s connectSchema
	var parts struct {
		Schema json.RawMessage `json:"schema"`
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if d.Decode(&parts) != nil || json.Unmarshal(parts.Schema, &s) != nil || s.Type == "" {
		return doc{v: v, raw: raw}, nil // two ordinary fields that happen to have these names
	}
	n := s.node(0)
	return doc{v: n.write(payload), n: n}, nil
}

// connectSchema is the schema that Kafka Connect's JsonConverter writes into each message.
type connectSchema struct {
	Type       string            `json:"type"`
	Optional   bool              `json:"optional"`
	Field      string            `json:"field"`
	Name       string            `json:"name"`
	Parameters map[string]string `json:"parameters"`
	Fields     []connectSchema   `json:"fields"`
	Items      *connectSchema    `json:"items"`
	Values     *connectSchema    `json:"values"`
}
