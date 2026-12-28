package proof

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/worker"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

const mongoID = "_id"

type mongoSource struct {
	named  func(string) string // how the copy writes a field name
	client *mongo.Client
	at     *address
	scan   *mongo.Collection // may read from a secondary
	exact  *mongo.Collection // the primary, whose positions we compare with
	plan   *plan
	who    *people
	idType bson.Type // of every _id, 0 when they differ or cannot be used for ranges

	all    *mongo.Cursor // reads the whole collection, see page
	nextTo *string       // last key all returned; nil before the first
}

func openMongo(ctx context.Context, t *task, fields fieldList, who *people) (_ source, _ *plan, err error) {
	a := &t.Source
	if len(t.PrimaryKeys) != 1 || t.PrimaryKeys[0] != mongoID {
		// Streams without a declared key are given "id". For a collection that means _id.
		if len(t.PrimaryKeys) != 1 || t.PrimaryKeys[0] != "id" || slices.ContainsFunc(fields, func(f field) bool { return f.Name == "id" }) {
			return nil, nil, worker.Permanent(errors.New("a MongoDB collection can only be compared by _id"))
		}
	}
	p, err := newPlanFor(fields, nil, []string{mongoID}, t.Steps, t.Choice, t.view)
	if err != nil {
		return nil, nil, err
	}
	p.columns[p.keys[0]].src.name = mongoID // the copy may write it in another way
	opts, err := a.mongoOptions()
	if err != nil {
		return nil, nil, err
	}
	client, err := mongo.Connect(opts)
	if err != nil {
		return nil, nil, worker.Permanent(errors.New("the source's connection settings cannot be used"))
	}
	name := t.SourceSchema
	if name == "" {
		name = a.Database
	}
	db := client.Database(name)
	m := &mongoSource{client: client, at: a, plan: p, who: who, named: t.view.named, scan: db.Collection(t.SourceTable),
		exact: db.Collection(t.SourceTable, options.Collection().SetReadPreference(readpref.Primary()))}
	if m.idType, err = m.oneIDType(ctx); err != nil {
		m.close()
		return nil, nil, fmt.Errorf("read the source: %w", m.explain(err))
	}
	return m, p, nil
}

func (a *address) mongoOptions() (*options.ClientOptions, error) {
	hosts := net.JoinHostPort(a.Host, strconv.Itoa(a.Port))
	more := setting(a.Config, "extra_hosts")
	if more != "" {
		hosts += "," + more
	}
	params := strings.TrimLeft(setting(a.Config, "extra_uri_params"), "?&")
	opts := options.Client().ApplyURI("mongodb://" + hosts + "/?" + params).SetDialer(connect.Dialer{}) // also for the members the server names
	if err := opts.Validate(); err != nil {
		return nil, worker.Permanent(errors.New("the source's connection settings cannot be used"))
	}
	replicaSet := setting(a.Config, "replica_set", "replicaSet")
	if replicaSet != "" {
		opts.SetReplicaSet(replicaSet)
	} else if more == "" {
		opts.SetDirect(true)
	}
	if pref := setting(a.Config, "read_preference", "readPreference"); pref != "" {
		mode, err := readpref.ModeFromString(pref)
		if err != nil {
			return nil, worker.Permanent(errors.New("the source's read preference is not valid"))
		}
		rp, err := readpref.New(mode)
		if err != nil {
			return nil, worker.Permanent(errors.New("the source's read preference is not valid"))
		}
		opts.SetReadPreference(rp)
	}
	if a.Username != "" && a.Password != "" {
		db := setting(a.Config, "auth_source", "authSource")
		if db == "" {
			db = "admin"
		}
		opts.SetAuth(options.Credential{AuthSource: db, Username: plain(a.Username), Password: plain(a.Password)})
	}
	tlsc, err := a.tlsConfig()
	if err != nil {
		return nil, err
	}
	if tlsc != nil {
		if more != "" {
			tlsc.ServerName = "" // the driver sets the name of each member
		}
		opts.SetTLSConfig(tlsc)
	}
	return opts.SetAppName(appName).SetMaxPoolSize(2).SetConnectTimeout(connectTime).SetServerSelectionTimeout(connectTime), nil
}

// plain undoes URL escapes: some sources were saved with an escaped password.
func plain(s string) string {
	if u, err := url.PathUnescape(s); err == nil {
		return u
	}
	return s
}

func (m *mongoSource) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if m.all != nil {
		m.all.Close(ctx)
	}
	m.client.Disconnect(ctx)
}

// explain drops texts that may quote a document.
func (m *mongoSource) explain(err error) error {
	var c mongo.CommandError
	switch {
	case err == nil:
		return nil
	case mongo.IsTimeout(err) && errors.As(err, &c) && c.Code == 50: // maxTimeMS
		return errSlow
	case errors.As(err, &c):
		err := fmt.Errorf("the source refused a query with MongoDB error %d (%s)", c.Code, c.Name)
		if c.Code == 13 || c.Code == 18 {
			return worker.Permanent(err)
		}
		return err
	}
	return m.at.clean(err)
}

// oneIDType looks at the smallest and the largest _id. MongoDB sorts by type first, so when
// both have one type, every _id has it.
func (m *mongoSource) oneIDType(ctx context.Context) (bson.Type, error) {
	var ends [2]bson.Type
	for i, dir := range []int{1, -1} {
		raw, err := m.exact.FindOne(ctx, bson.D{}, options.FindOne().SetSort(bson.D{{Key: mongoID, Value: dir}}).
			SetProjection(bson.D{{Key: mongoID, Value: 1}})).Raw()
		if errors.Is(err, mongo.ErrNoDocuments) {
			return bson.TypeObjectID, nil
		}
		if err != nil {
			return 0, err
		}
		ends[i] = raw.Lookup(mongoID).Type
		if ends[i] == bson.TypeInt32 {
			ends[i] = bson.TypeInt64
		}
	}
	if ends[0] != ends[1] {
		return 0, nil
	}
	switch ends[0] {
	case bson.TypeObjectID, bson.TypeString, bson.TypeInt64:
		return ends[0], nil
	}
	return 0, nil
}

func (m *mongoSource) ranged() bool { return m.idType != 0 }

// page goes on with one cursor over the whole collection when the caller reads it from the
// start, page after page. Other ranges get a query of their own.
func (m *mongoSource) page(ctx context.Context, after, to *string, limit int) ([]record, error) {
	if to == nil && (after == nil || m.nextTo != nil && *after == *m.nextTo) {
		return m.following(ctx, after == nil, limit)
	}
	filter := bson.D{}
	for _, end := range []struct {
		op  string
		key *string
	}{{"$gt", after}, {"$lte", to}} {
		if end.key != nil {
			id, err := m.id(*end.key)
			if err != nil {
				return nil, err
			}
			filter = append(filter, bson.E{Key: end.op, Value: id})
		}
	}
	return m.find(ctx, m.scan, bson.D{{Key: mongoID, Value: filter}}, limit)
}

func (m *mongoSource) following(ctx context.Context, start bool, limit int) ([]record, error) {
	if start {
		if m.all != nil {
			m.all.Close(ctx)
		}
		c, err := m.scan.Find(ctx, bson.D{}, options.Find().SetSort(bson.D{{Key: mongoID, Value: 1}}).SetBatchSize(int32(limit)))
		if err != nil {
			return nil, m.explain(err)
		}
		m.all, m.nextTo = c, nil
	}
	out := make([]record, 0, limit)
	for len(out) < limit && m.all.Next(ctx) {
		r, err := m.record(m.all.Current)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if len(out) > 0 {
		m.nextTo = &out[len(out)-1].key
	}
	return out, m.explain(m.all.Err())
}

func (m *mongoSource) find(ctx context.Context, c *mongo.Collection, filter bson.D, limit int) ([]record, error) {
	ctx, cancel := context.WithTimeout(ctx, statementTime)
	defer cancel()
	opts := options.Find().SetSort(bson.D{{Key: mongoID, Value: 1}}).SetLimit(int64(limit))
	cur, err := c.Find(ctx, filter, opts)
	if err != nil {
		return nil, m.explain(err)
	}
	defer cur.Close(context.WithoutCancel(ctx))
	var out []record
	for cur.Next(ctx) {
		r, err := m.record(cur.Current)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, m.explain(cur.Err())
}

// id turns a key back into the _id. It is only used when all _ids have one type.
func (m *mongoSource) id(key string) (any, error) {
	switch m.idType {
	case bson.TypeObjectID:
		return bson.ObjectIDFromHex(key)
	case bson.TypeInt64:
		return strconv.ParseInt(key, 10, 64)
	}
	return key, nil
}

// spellings lists every _id that the lake writes as this key.
func (m *mongoSource) spellings(key string) []any {
	out := []any{key}
	if id, err := bson.ObjectIDFromHex(key); err == nil {
		out = append(out, id)
	}
	if n, err := strconv.ParseInt(key, 10, 64); err == nil {
		out = append(out, n)
	} else if d, err := bson.ParseDecimal128(key); err == nil {
		out = append(out, d)
	}
	if raw, err := base64.StdEncoding.DecodeString(key); err == nil && m.plan.keyForms()[0] == fBytes {
		out = append(out, bson.Binary{Data: raw})
	}
	if id, err := hex.DecodeString(strings.ReplaceAll(key, "-", "")); err == nil && len(id) == 16 {
		out = append(out, bson.Binary{Subtype: bson.TypeBinaryUUID, Data: id})
	}
	if at, err := time.Parse(time.RFC3339, key); err == nil {
		out = append(out, bson.NewDateTimeFromTime(at))
	}
	return out
}

func (m *mongoSource) byKeys(ctx context.Context, keys []string) (map[string]record, error) {
	out := make(map[string]record, len(keys))
	for part := range slices.Chunk(keys, keysPerQuery) {
		var ids bson.A
		for _, key := range part {
			ids = append(ids, m.spellings(key)...)
		}
		found, err := m.find(ctx, m.exact, bson.D{{Key: mongoID, Value: bson.D{{Key: "$in", Value: ids}}}}, 0)
		if err != nil {
			return nil, err
		}
		for _, r := range found {
			out[r.key] = r
		}
		rest(ctx, 20*time.Millisecond)
	}
	return out, nil
}

func (m *mongoSource) mark(ctx context.Context) (connect.Mark, error) { return logEnd(m.position(ctx)) }

// position is the primary's operation time. A change has its time before a read can see it.
func (m *mongoSource) position(ctx context.Context) (contract.Pos, error) {
	ctx, cancel := context.WithTimeout(ctx, statementTime)
	defer cancel()
	raw, err := m.client.Database("admin").RunCommand(ctx, bson.D{{Key: "hello", Value: 1}},
		options.RunCmd().SetReadPreference(readpref.Primary())).Raw()
	if err != nil {
		return contract.Pos{}, m.explain(err)
	}
	t, i, ok := raw.Lookup("operationTime").TimestampOK()
	if !ok {
		return contract.Pos{}, errors.New("the source is not a replica set, so it has no positions")
	}
	return contract.Pos{uint64(t), uint64(i), 0}, nil
}

func (m *mongoSource) record(doc bson.Raw) (record, error) {
	elems, err := doc.Elements()
	if err != nil {
		return record{}, errors.New("a source document cannot be read")
	}
	values := make(map[string]bson.RawValue, len(elems))
	for _, e := range elems {
		if !m.plan.chosen.copies(e.Key()) {
			continue
		}
		name := m.plan.chosen.nameOf(e.Key())
		if m.named != nil {
			name = m.named(name)
		}
		values[name] = e.Value()
		if low := strings.ToLower(name); !m.plan.inLake[low] && len(m.plan.unseen) < 1000 {
			m.plan.unseen[low] = true
		}
	}
	mk := newMaker(m.plan)
	for i := range m.plan.columns {
		c := &m.plan.columns[i]
		v, ok := values[c.lake]
		if !ok {
			mk.set(i, "", true)
			continue
		}
		if i == m.plan.keys[0] && (v.Type == bson.TypeEmbeddedDocument || v.Type == bson.TypeArray || v.Type == bson.TypeDouble) {
			return record{}, worker.Permanent(errors.New("a collection whose _id is a document or a floating-point number cannot be compared"))
		}
		text, null := canonAny(tree(v), c.form, c.typ)
		mk.set(i, text, null)
	}
	r := mk.record()
	if m.who.field != "" {
		if v, err := doc.LookupErr(strings.Split(m.who.field, ".")...); err == nil {
			if x := tree(v); x != nil {
				_, number := x.(json.Number)
				r.suppressed = m.who.erased(scalarText(x), number)
			}
		}
	}
	return r, nil
}

// tree writes a value the way the workers do, see "How values are written" in the contract.
func tree(v bson.RawValue) any {
	switch v.Type {
	case bson.TypeNull, bson.TypeUndefined:
		return nil
	case bson.TypeBoolean:
		return v.Boolean()
	case bson.TypeInt32:
		return json.Number(strconv.FormatInt(int64(v.Int32()), 10))
	case bson.TypeInt64:
		return json.Number(strconv.FormatInt(v.Int64(), 10))
	case bson.TypeDouble:
		f := v.Double()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil // JSON has no such number
		}
		return json.Number(strconv.FormatFloat(f, 'g', -1, 64))
	case bson.TypeDecimal128:
		return v.Decimal128().String()
	case bson.TypeString:
		return v.StringValue()
	case bson.TypeSymbol:
		return v.Symbol()
	case bson.TypeJavaScript:
		return v.JavaScript()
	case bson.TypeObjectID:
		return v.ObjectID().Hex()
	case bson.TypeDateTime:
		return v.Time().UTC().Format(time.RFC3339Nano)
	case bson.TypeTimestamp:
		t, i := v.Timestamp()
		return fmt.Sprintf("%d.%d", t, i)
	case bson.TypeBinary:
		_, data := v.Binary()
		return base64.StdEncoding.EncodeToString(data)
	case bson.TypeRegex:
		pattern, _ := v.Regex()
		return pattern
	case bson.TypeEmbeddedDocument:
		out := map[string]any{}
		if elems, err := v.Document().Elements(); err == nil {
			for _, e := range elems {
				out[e.Key()] = tree(e.Value())
			}
		}
		return out
	case bson.TypeArray:
		out := []any{}
		if values, err := v.Array().Values(); err == nil {
			for _, x := range values {
				out = append(out, tree(x))
			}
		}
		return out
	}
	return v.String()
}
