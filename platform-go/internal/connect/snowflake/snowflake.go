// Package snowflake writes to Snowflake. Every batch is one compressed file on a temporary stage and
// one MERGE in a transaction, so a batch is there whole or not at all, and once.
//
// The transaction also keeps the order. When the connection is lost, the statements of the old
// session can only be stored if COMMIT was sent, and until then they hold the lock on the table that
// the next session waits for. A transaction without its session is rolled back by Snowflake.
//
// The cost module has its own login of the type snowflake that only reads the query history. It
// does not use this package.
package snowflake

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"database/sql"
	"encoding/pem"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	sf "github.com/snowflakedb/gosnowflake/v2"

	"dcraft/platform/internal/connect"
)

func init() {
	connect.RegisterDestination("snowflake", open)
	_ = sf.GetLogger().SetLogLevel("OFF") // it could log statements
}

type destination struct {
	db        *sql.DB
	conn      *sql.Conn // one session: the stage belongs to it
	database  string
	stage     string
	exact     bool // keep the letter case of names
	transient bool
	retention int
	files     int
	noting    map[string]bool // by table: whether a reload notes its keys, see reload.go
}

var accountName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

func open(_ context.Context, s connect.Settings) (connect.Destination, error) {
	if err := s.Need("account", "username", "private_key", "warehouse", "database"); err != nil {
		return nil, err
	}
	key, err := readKey(s.Str("private_key"))
	if err != nil {
		return nil, connect.Fatal(err)
	}
	account := strings.TrimSuffix(strings.ToLower(s.Str("account")), ".snowflakecomputing.com")
	if !accountName.MatchString(account) {
		return nil, connect.Fatal(errors.New("the Snowflake account name is not valid; it looks like myorg-myaccount"))
	}
	yes, no, wait, utc := "true", "false", "600", "UTC"
	cfg := sf.Config{Account: account, User: s.Str("username"), Authenticator: sf.AuthTypeJwt, PrivateKey: key,
		Role: s.Str("role"), Warehouse: s.Str("warehouse"), Database: s.Str("database"), Application: "connect", LoginTimeout: time.Minute,
		Params: map[string]*string{"ABORT_DETACHED_QUERY": &yes, "CLIENT_SESSION_KEEP_ALIVE": &yes, "QUOTED_IDENTIFIERS_IGNORE_CASE": &no,
			"LOCK_TIMEOUT": &wait, "TIMEZONE": &utc}}
	dsn, err := sf.DSN(&cfg) // checks the settings and fills in the host
	if err != nil {
		return nil, connect.Fatal(errors.New("the Snowflake settings cannot be used"))
	}
	full, err := sf.ParseDSN(dsn)
	if err != nil {
		return nil, connect.Fatal(errors.New("the Snowflake settings cannot be used"))
	}
	d := &destination{db: sql.OpenDB(sf.NewConnector(sf.SnowflakeDriver{}, *full)), database: s.Str("database"), noting: map[string]bool{},
		exact: !s.Bool("capital_names", true), transient: s.Bool("transient", false), retention: s.Int("retention_days", 1)}
	if d.retention < 0 || d.retention > 90 || d.transient && d.retention > 1 {
		_ = d.db.Close()
		return nil, connect.Fatal(errors.New("the days of Time Travel must be 0 to 90, or 0 to 1 for tables without Fail-safe"))
	}
	return d, nil
}

// readKey reads an RSA key in PEM. A key with a passphrase is refused: Go cannot open it.
func readKey(text string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(strings.ReplaceAll(text, `\n`, "\n")))
	if block == nil {
		return nil, errors.New("the private key is not in PEM format, with its BEGIN and END lines")
	}
	if strings.Contains(block.Type, "ENCRYPTED") || block.Headers["DEK-Info"] != "" {
		return nil, errors.New("the private key has a passphrase; enter a key without one")
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		if r, ok := k.(*rsa.PrivateKey); ok {
			return r, nil
		}
	}
	return nil, errors.New("the private key is not an RSA key")
}

func (d *destination) Close() error {
	if d.conn != nil {
		_ = d.conn.Close()
	}
	return d.db.Close()
}

func (d *destination) session(ctx context.Context) (*sql.Conn, error) {
	if d.conn != nil {
		return d.conn, nil
	}
	c, err := d.db.Conn(ctx)
	if err != nil {
		return nil, explain(err)
	}
	d.conn = c
	return c, nil
}

func (d *destination) exec(ctx context.Context, statement string, args ...any) error {
	c, err := d.session(ctx)
	if err != nil {
		return err
	}
	_, err = c.ExecContext(ctx, statement, args...)
	return explain(err)
}

func (d *destination) Check(ctx context.Context) error {
	c, err := d.session(ctx)
	if err != nil {
		return err
	}
	var warehouse, database sql.NullString
	if err := c.QueryRowContext(ctx, "SELECT CURRENT_WAREHOUSE(), CURRENT_DATABASE()").Scan(&warehouse, &database); err != nil {
		return explain(err)
	}
	if !warehouse.Valid || !database.Valid {
		missing := "warehouse"
		if warehouse.Valid {
			missing = "database"
		}
		return connect.Fatal(fmt.Errorf("the %s does not exist, or the role may not use it", missing))
	}
	// Reads something with the warehouse, so that a missing right to run it shows here.
	var n int
	return explain(c.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+quote(database.String)+".INFORMATION_SCHEMA.SCHEMATA").Scan(&n))
}

// transaction runs statements that are stored together or not at all.
func (d *destination) transaction(ctx context.Context, do func(tx *sql.Tx) error) error {
	c, err := d.session(ctx)
	if err != nil {
		return err
	}
	tx, err := c.BeginTx(ctx, nil)
	if err != nil {
		return explain(err)
	}
	if err := do(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return refused(err)
	}
	return nil
}

// explain gives an error for people. Use it only for statements without rows.
func explain(err error) error {
	var e *sf.SnowflakeError
	switch {
	case err == nil:
		return nil
	case !errors.As(err, &e):
		return fmt.Errorf("Snowflake: %w", err)
	case e.Number >= 390100 && e.Number < 390300 && e.Number != 390112 && e.Number != 390114: // those two are an expired session
		return connect.Fatal(fmt.Errorf("Snowflake refuses the sign-in (error %d); check the user name, its public key and the role", e.Number))
	case e.Number == 3001 || e.Number == 2003 || e.Number == 2043:
		return connect.Fatal(fmt.Errorf("something is missing in Snowflake, or the role may not use it (error %d): %s", e.Number, short(e.Error())))
	}
	return fmt.Errorf("Snowflake error %d: %s", e.Number, short(e.Error()))
}

// refused explains an error of a statement that read rows. Its text can hold values, so it is left out.
func refused(err error) error {
	var e *sf.SnowflakeError
	switch {
	case err == nil:
		return nil
	case !errors.As(err, &e):
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return errors.New("the connection to Snowflake was lost")
	case strings.HasPrefix(e.SQLState, "22"): // data exceptions
		return connect.BadRow(fmt.Errorf("Snowflake does not accept a value (error %d, query %s)", e.Number, e.QueryID))
	}
	return fmt.Errorf("Snowflake refused the batch (error %d, query %s)", e.Number, e.QueryID)
}

func short(s string) string {
	if r := []rune(s); len(r) > 400 {
		return string(r[:400]) + " ..."
	}
	return s
}

func quote(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }
