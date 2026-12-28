package outside

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"

	"dcraft/platform/internal/erase"
	"dcraft/platform/internal/person"
	"dcraft/platform/internal/proof"
	"dcraft/platform/internal/worker"
)

// mongoSystem deletes whole documents. MongoDB has no foreign keys, so nothing hangs on them that it knows of.
type mongoSystem struct {
	client *mongo.Client
	tunnel io.Closer
	place  *place
	login  *proof.Login
}

func openMongo(p *place, login *proof.Login, dial proof.Dial, tunnel io.Closer) (system, error) {
	client, err := login.Mongo(dial)
	if err != nil {
		return nil, errors.Join(err, tunnel.Close())
	}
	for _, i := range p.Items {
		if i.Column == "" {
			return nil, worker.Permanent(errors.Join(fmt.Errorf("MongoDB has no foreign keys, so the field that says who a document of %s is about must be named", i.Name), client.Disconnect(context.Background()), tunnel.Close()))
		}
	}
	return &mongoSystem{client: client, tunnel: tunnel, place: p, login: login}, nil
}

func (m *mongoSystem) Close() error {
	return errors.Join(m.client.Disconnect(context.Background()), m.tunnel.Close())
}

func (m *mongoSystem) explain(doing string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", doing, m.login.Clean(proof.ExplainMongo(err)))
}

func (m *mongoSystem) collection(i item) *mongo.Collection {
	db := i.Schema
	if db == "" {
		db = m.login.Database()
	}
	return m.client.Database(db).Collection(i.Name, options.Collection().SetReadConcern(readconcern.Majority()).SetWriteConcern(writeconcern.Majority()))
}

func name(c *mongo.Collection) string { return c.Database().Name() + "." + c.Name() }

// filter finds the person in a field, whatever type it has. A text may differ in letter case and in spaces around it.
func filter(field string, who erase.Person) bson.D {
	var any bson.A
	have := map[string]bool{}
	for _, v := range who.Values() {
		any = append(any, bson.Regex{Pattern: `^\s*` + regexp.QuoteMeta(v) + `\s*$`, Options: "iu"})
		if n, ok := person.PlainNumber(v); ok && !have[n] {
			have[n] = true
			if whole, err := strconv.ParseInt(n, 10, 64); err == nil {
				any = append(any, whole) // finds 7.0 and the decimal 7, too
			} else if d, err := bson.ParseDecimal128(n); err == nil {
				any = append(any, d)
			}
		}
		if raw, err := hex.DecodeString(v); err == nil && len(raw) == 12 {
			any = append(any, bson.ObjectID(raw))
		}
	}
	for _, b := range asBytes(who.Values()) {
		types := []byte{bson.TypeBinaryGeneric}
		if len(b) == 16 {
			types = append(types, bson.TypeBinaryUUID, bson.TypeBinaryUUIDOld)
		}
		for _, t := range types {
			any = append(any, bson.Binary{Subtype: t, Data: b})
		}
	}
	return bson.D{{Key: field, Value: bson.D{{Key: "$in", Value: any}}}}
}

func (m *mongoSystem) Check(ctx context.Context) (*report, error) {
	r := &report{Parts: []part{}, Notes: []string{"MongoDB does not say which other documents belong to a person. Name every collection that has them"}}
	for _, i := range m.place.Items {
		c := m.collection(i)
		specs, err := c.Database().ListCollectionSpecifications(ctx, bson.D{{Key: "name", Value: i.Name}})
		if err != nil {
			return nil, m.explain("list the collections of "+c.Database().Name(), err)
		}
		if len(specs) == 0 {
			return nil, worker.Permanent(fmt.Errorf("the collection %s does not exist, or this account may not see it", name(c)))
		}
		if specs[0].Type != "collection" {
			return nil, worker.Permanent(fmt.Errorf("%s is a %s. Documents can only be deleted from an ordinary collection", name(c), specs[0].Type))
		}
		// A deletion that cannot match any document still needs the right to delete.
		if _, err := c.DeleteMany(ctx, bson.D{{Key: "_id", Value: bson.D{{Key: "$in", Value: bson.A{}}}}}); err != nil {
			return nil, m.explain("try the right to delete in "+name(c), err)
		}
	}
	return r, nil
}

func (m *mongoSystem) Look(ctx context.Context, who erase.Person) (*report, error) {
	ctx, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	r := &report{}
	for _, i := range m.place.Items {
		c := m.collection(i)
		n, err := c.CountDocuments(ctx, filter(i.Column, who))
		if err != nil {
			return nil, m.explain("count the documents in "+name(c), err)
		}
		r.add(part{Name: name(c), Rows: n, How: "by the field " + i.Column, Effect: "delete"})
	}
	return r, nil
}

func (m *mongoSystem) Erase(ctx context.Context, who erase.Person) (*report, error) {
	if m.place.ReadOnly {
		return nil, worker.Permanent(errors.New("nothing may be deleted here, because the owner does it"))
	}
	r, err := m.Look(ctx, who)
	if err != nil {
		return nil, err
	}
	if r.Blocked = changed(r.Parts, m.place.Approved); r.Blocked != "" {
		return r, nil
	}
	ctx, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	r.Left = 0
	for n, i := range m.place.Items { // one after the other: a stop half way is made good by the next try
		c := m.collection(i)
		done, err := c.DeleteMany(ctx, filter(i.Column, who))
		if err != nil {
			return nil, m.explain("delete from "+name(c), err)
		}
		r.Parts[n].Rows = done.DeletedCount
	}
	return r, nil
}
