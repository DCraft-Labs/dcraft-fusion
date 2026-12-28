package staged

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"dcraft/platform/internal/connect"
)

// Login is how the system is reached. Only the simple protocol is used, and no parameters: neither system is a
// PostgreSQL, and both only promise to understand statements. So a statement never holds a value of a row.
type Login struct {
	Host, Database, User, Password string
	Port                           int
	Plain                          bool     // no TLS; only for tests
	Begin                          []string // statements for every new session
}

func (l Login) config() (*pgconn.Config, error) {
	cfg, err := pgconn.ParseConfig("sslmode=disable") // the encryption is set below
	if err != nil {
		return nil, errors.New("the PostgreSQL settings of this computer cannot be read")
	}
	cfg.Host, cfg.Port, cfg.Database, cfg.User, cfg.Password, cfg.Fallbacks = l.Host, uint16(l.Port), l.Database, l.User, l.Password, nil
	cfg.ConnectTimeout = 30 * time.Second
	cfg.DialFunc, cfg.LookupFunc = connect.Dial, func(_ context.Context, host string) ([]string, error) { return []string{host}, nil }
	cfg.RuntimeParams = map[string]string{"application_name": "dcraft-connect"}
	if !l.Plain {
		cfg.TLSConfig = &tls.Config{ServerName: l.Host, MinVersion: tls.VersionTLS12}
	}
	return cfg, nil
}

var errLost = errors.New("the connection was lost in the middle of a batch")

// said is an error that is explained already.
type said struct{ error }

func (s said) Unwrap() error { return s.error }

func (d *Destination) session(ctx context.Context) (*pgconn.PgConn, error) {
	c, err := d.connected(ctx)
	if err != nil {
		return nil, said{err}
	}
	return c, nil
}

func (d *Destination) connected(ctx context.Context) (*pgconn.PgConn, error) {
	if d.conn != nil && !d.conn.IsClosed() {
		return d.conn, nil
	}
	if d.inside {
		return nil, errLost // a new session would run the rest outside of the transaction
	}
	if err := connect.Reachable(ctx, d.login.Host, d.login.Port); err != nil {
		return nil, err
	}
	cfg, err := d.login.config()
	if err != nil {
		return nil, err
	}
	conn, err := pgconn.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, d.explain(err)
	}
	for _, statement := range d.login.Begin {
		if _, err := conn.Exec(ctx, statement).ReadAll(); err != nil {
			_ = conn.Close(context.WithoutCancel(ctx))
			return nil, d.explain(err)
		}
	}
	d.conn = conn
	return conn, nil
}

// exec runs one statement and gives the number of rows it changed. The error is the one of the driver.
func (d *Destination) exec(ctx context.Context, statement string) (int64, error) {
	c, err := d.session(ctx)
	if err != nil {
		return 0, err
	}
	results, err := c.Exec(ctx, statement).ReadAll()
	if err != nil {
		return 0, err
	}
	var n int64
	for _, r := range results {
		n += r.CommandTag.RowsAffected()
	}
	return n, nil
}

// query gives every row as text. What each gets is only valid during the call.
func (d *Destination) query(ctx context.Context, statement string, each func([][]byte) error) error {
	c, err := d.session(ctx)
	if err != nil {
		return err
	}
	all := c.Exec(ctx, statement)
	var stopped error
	for all.NextResult() {
		r := all.ResultReader()
		for r.NextRow() {
			if stopped == nil {
				if stopped = each(r.Values()); stopped != nil {
					_ = c.Close(context.WithoutCancel(ctx)) // the rest of a large table is not wanted
				}
			}
		}
	}
	err = all.Close()
	if stopped != nil {
		return stopped
	}
	return d.explain(err)
}

// transaction runs do in a transaction that no other session of this product can run at the same time for this
// table. When a connection is lost after COMMIT was sent, the old session may still be storing the batch while a
// new one writes it again: without the lock both would insert the same new rows.
func (d *Destination) transaction(ctx context.Context, t *connect.Target, do func() error) error {
	if _, err := d.exec(ctx, "BEGIN"); err != nil {
		return d.explain(err)
	}
	d.inside = true
	defer func() { d.inside = false }()
	_, err := d.exec(ctx, d.how.Lock(t))
	if err != nil {
		err = d.refused(err)
	} else {
		err = do()
	}
	if err != nil {
		undo, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if _, e := d.exec(undo, "ROLLBACK"); e != nil {
			d.drop()
		}
		return err
	}
	if _, err := d.exec(ctx, "COMMIT"); err != nil {
		d.drop()
		return d.refused(err)
	}
	return nil
}

// drop ends the session, and with it a transaction that is still open.
func (d *Destination) drop() {
	if d.conn != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = d.conn.Close(ctx)
		d.conn = nil
	}
}

// explain gives an error for people. Use it only for statements without rows.
func (d *Destination) explain(err error) error {
	var e *pgconn.PgError
	name := d.how.Name()
	switch {
	case err == nil || errors.As(err, new(said)):
		return err
	case !errors.As(err, &e):
		if d.how.Refuses(err.Error()) {
			return connect.Fatal(fmt.Errorf("%s refuses the sign-in; check the user name and the password or token", name))
		}
		return fmt.Errorf("%s: %w", name, err)
	case strings.HasPrefix(e.Code, "28") || d.how.Refuses(e.Message):
		return connect.Fatal(fmt.Errorf("%s refuses the sign-in; check the user name and the password or token", name))
	case e.Code == "42501" || e.Code == "3D000":
		return connect.Fatal(fmt.Errorf("something is missing in %s, or the user may not use it: %s", name, short(e.Message)))
	}
	return fmt.Errorf("%s error %s: %s", name, e.Code, short(e.Message))
}

// refused explains an error of a statement that read rows. Its text can hold values, so it is left out.
func (d *Destination) refused(err error) error {
	var e *pgconn.PgError
	name := d.how.Name()
	switch {
	case err == nil || errors.As(err, new(said)):
		return err
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return err
	case !errors.As(err, &e):
		return fmt.Errorf("the connection to %s was lost", name)
	}
	if why, bad := d.how.Batch(e); why != "" {
		if bad {
			return connect.BadRow(errors.New(why))
		}
		return errors.New(why)
	}
	if strings.HasPrefix(e.Code, "22") { // data exceptions
		return connect.BadRow(fmt.Errorf("%s does not accept a value (error %s)", name, e.Code))
	}
	return fmt.Errorf("%s refused the batch (error %s)", name, e.Code)
}

func short(s string) string {
	if r := []rune(s); len(r) > 400 {
		return string(r[:400]) + " ..."
	}
	return s
}

// Quote writes a name in a statement.
func Quote(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }

// Text writes a text in a statement. Names with a backslash were refused before: Redshift reads it as an escape.
func Text(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
