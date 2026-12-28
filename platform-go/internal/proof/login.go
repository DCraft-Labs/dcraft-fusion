package proof

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"dcraft/platform/internal/worker"
)

// Dial opens a connection, either straight (connect.Dial) or through an SSH tunnel.
type Dial = func(ctx context.Context, network, address string) (net.Conn, error)

// Login is a source database and who logs in, for another package that works in the source. Never print it.
type Login struct{ a address }

func (l *Login) UnmarshalJSON(raw []byte) error { return json.Unmarshal(raw, &l.a) }
func (l *Login) Engine() string                 { return l.a.Engine }
func (l *Login) Database() string               { return l.a.Database }
func (l *Login) Address() (string, int)         { return l.a.Host, l.a.Port }
func (l *Login) Clean(err error) error          { return l.a.clean(err) }

// Postgres opens the database with the settings the workers of this product use.
func (l *Login) Postgres(dial Dial) (*sql.DB, error) {
	c, err := l.a.postgresConfig()
	if err != nil {
		return nil, err
	}
	c.DialFunc = dial
	c.RuntimeParams["application_name"], c.DefaultQueryExecMode = "dcraft-erase", pgx.QueryExecModeExec
	return stdlib.OpenDB(*c), nil
}

func (l *Login) MySQL(dial Dial) (*sql.DB, error) {
	c := mysql.NewConfig()
	c.User, c.Passwd, c.DBName = l.a.Username, l.a.Password, l.a.Database
	c.Net, c.Addr = "tcp", net.JoinHostPort(l.a.Host, strconv.Itoa(l.a.Port))
	c.DialFunc, c.Timeout, c.Logger = dial, connectTime, &mysql.NopLogger{}
	c.ClientFoundRows, c.InterpolateParams = true, false // the values go beside the statement, so that no log of ours or theirs mixes them
	var err error
	if c.TLS, err = l.a.tlsConfig(); err != nil {
		return nil, err
	}
	if c.TLS == nil && setting(l.a.SSLConfig, "ssl_mode") != "disable" {
		c.TLSConfig = "preferred"
	}
	connector, err := mysql.NewConnector(c)
	if err != nil {
		return nil, worker.Permanent(errors.New("the connection settings of the database cannot be used"))
	}
	return sql.OpenDB(connector), nil
}

type dialer struct{ dial Dial }

func (d dialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return d.dial(ctx, network, address)
}

func (l *Login) Mongo(dial Dial) (*mongo.Client, error) {
	opts, err := l.a.mongoOptions()
	if err != nil {
		return nil, err
	}
	opts.ReadPreference = nil // always the primary: a member behind it could still show a row, or not show it yet
	client, err := mongo.Connect(opts.SetAppName("dcraft-erase").SetDialer(dialer{dial}))
	if err != nil {
		return nil, worker.Permanent(errors.New("the connection settings of the database cannot be used"))
	}
	return client, nil
}

// ExplainMongo drops texts that may quote a document.
func ExplainMongo(err error) error {
	var c mongo.CommandError
	if errors.As(err, &c) {
		err := fmt.Errorf("the database answered with MongoDB error %d (%s)", c.Code, c.Name)
		if c.Code == 13 || c.Code == 18 {
			return worker.Permanent(err)
		}
		return err
	}
	return err
}
