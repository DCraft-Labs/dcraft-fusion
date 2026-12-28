// Package clickhouse writes to ClickHouse 23.3 or newer, on its own server or in ClickHouse Cloud.
//
// A table orders is stored as orders__versions, a ReplacingMergeTree(_cdc_version, _cdc_deleted).
// Every batch only adds rows: a newer state of a key, or a mark that the key is deleted. ClickHouse
// throws old states away when it merges, at a time it chooses. Until then a plain SELECT on
// orders__versions shows them. So the name orders is a view with FINAL, which is always right.
//
// The version is the order of the batches. A batch that arrives twice adds the same rows with a
// higher version, which changes nothing in the view, and a crash in the middle of a batch leaves
// rows that the next attempt replaces.
package clickhouse

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/warehouse"
)

func init() { connect.RegisterDestination("clickhouse", open) }

type destination struct {
	db       driver.Conn
	versions warehouse.Versions
	seeded   map[string]bool // tables whose highest version was read
}

func open(ctx context.Context, s connect.Settings) (connect.Destination, error) {
	if err := s.Need("host", "username"); err != nil {
		return nil, err
	}
	o := &ch.Options{
		Auth:        ch.Auth{Username: s.Str("username"), Password: s.Str("password"), Database: "default"},
		DialTimeout: 15 * time.Second, ReadTimeout: 10 * time.Minute, MaxOpenConns: 4, MaxIdleConns: 2, ConnMaxLifetime: 10 * time.Minute,
		Compression: &ch.Compression{Method: ch.CompressionLZ4},
		// Without this the server may answer before the rows are stored, or drop a batch it has seen.
		Settings: ch.Settings{"async_insert": 0, "insert_deduplicate": 0},
	}
	port := 9000
	if s.Bool("tls", true) {
		port = 9440
		o.TLS = &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: !s.Bool("tls_verify", true)}
		if pem := s.Str("ca_certificate"); pem != "" {
			pool, err := x509.SystemCertPool()
			if err != nil {
				pool = x509.NewCertPool()
			}
			if !pool.AppendCertsFromPEM([]byte(pem)) {
				return nil, connect.Fatal(errors.New("the CA certificate is not a PEM certificate"))
			}
			o.TLS.RootCAs = pool
		}
	}
	port = s.Int("port", port)
	if err := connect.Reachable(ctx, s.Str("host"), port); err != nil {
		return nil, err
	}
	o.Addr = []string{net.JoinHostPort(s.Str("host"), strconv.Itoa(port))}
	o.DialContext = dial(s.Str("host"), o.TLS)
	db, err := ch.Open(o)
	if err != nil {
		return nil, connect.Fatal(errors.New("the ClickHouse settings cannot be used"))
	}
	return &destination{db: db, seeded: map[string]bool{}}, nil
}

// dial also does the encryption, because the driver leaves it to a dialer that it was given.
func dial(host string, secure *tls.Config) func(context.Context, string) (net.Conn, error) {
	return func(ctx context.Context, address string) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		conn, err := connect.Dial(ctx, "tcp", address)
		if err != nil || secure == nil {
			return conn, err
		}
		own := secure.Clone()
		own.ServerName = host
		over := tls.Client(conn, own)
		if err := over.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, err
		}
		return over, nil
	}
}

func (d *destination) Close() error { return d.db.Close() }

func (d *destination) Check(ctx context.Context) error {
	v, err := d.db.ServerVersion()
	if err != nil {
		return explain(err)
	}
	if v.Version.Major < 23 || v.Version.Major == 23 && v.Version.Minor < 3 {
		return connect.Fatal(fmt.Errorf("ClickHouse %d.%d is too old, 23.3 or newer is needed", v.Version.Major, v.Version.Minor))
	}
	var one uint8
	return explain(d.db.QueryRow(ctx, "SELECT 1").Scan(&one))
}

// Error codes of ClickHouse (src/Common/ErrorCodes.cpp).
const (
	unknownUser    = 192
	wrongPassword  = 193
	noAccess       = 497
	signInFailed   = 516
	tooManyParts   = 252
	unknownDB      = 81
	unknownTable   = 60
	unknownElement = 115 // a setting the server does not know
)

// refusedContent are errors about the values themselves.
var refusedContent = map[int32]bool{6: true, 26: true, 27: true, 38: true, 41: true, 69: true, 72: true, 131: true, 407: true}

// explain gives an error for people. The text of ClickHouse is only kept when no rows were sent.
func explain(err error) error {
	var e *ch.Exception
	switch {
	case err == nil:
		return nil
	case !errors.As(err, &e):
		return fmt.Errorf("ClickHouse: %w", err)
	}
	switch e.Code {
	case unknownUser, wrongPassword, signInFailed:
		return connect.Fatal(errors.New("ClickHouse refuses the user name or password"))
	case noAccess:
		return connect.Fatal(fmt.Errorf("the ClickHouse user has too few rights: %s", short(e.Message)))
	}
	return fmt.Errorf("ClickHouse error %d: %s", e.Code, short(e.Message))
}

// refused explains an error of a statement that carried rows, without its text.
func refused(err error) error {
	var e *ch.Exception
	if err == nil {
		return nil
	}
	if !errors.As(err, &e) {
		var n net.Error
		if errors.As(err, &n) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("the connection to ClickHouse was lost: %w", err)
		}
		return errors.New("the batch could not be sent to ClickHouse")
	}
	switch {
	case refusedContent[e.Code]:
		return connect.BadRow(fmt.Errorf("ClickHouse does not accept a value (error %d)", e.Code))
	case e.Code == noAccess:
		return connect.Fatal(errors.New("the ClickHouse user may not insert into this table"))
	case e.Code == tooManyParts:
		return errors.New("ClickHouse is behind with merging (error 252, too many parts); the batch is sent again later")
	case e.Code == unknownTable || e.Code == unknownDB:
		return errors.New("the table is gone from ClickHouse; it is created again")
	}
	return fmt.Errorf("ClickHouse refused the batch with error %d", e.Code)
}

func short(s string) string {
	if r := []rune(s); len(r) > 400 {
		return string(r[:400]) + " ..."
	}
	return s
}
