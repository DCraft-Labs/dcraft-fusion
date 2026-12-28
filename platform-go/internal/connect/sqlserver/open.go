// Package sqlserver reads SQL Server through change data capture (CDC). SQL Server copies the
// changes of a table into a change table; this package reads those in commit order.
//
// The documented function cdc.fn_cdc_get_all_changes_<name> is not used on purpose: it does not
// return __$command_id. Without it, "UPDATE t SET id = id + 1" comes out as insert 2, delete 2.
package sqlserver

import (
	"cmp"
	"context"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	mssql "github.com/microsoft/go-mssqldb"
	"github.com/microsoft/go-mssqldb/msdsn"

	"dcraft/platform/internal/connect"
)

func init() { connect.RegisterSource("sqlserver", open) }

const (
	pageRows   = 5000    // rows of a first load per query
	batchRows  = 5000    // rows sent at once
	pageBytes  = 8 << 20 // a page also ends here, so that large rows do not fill the memory
	firstTx    = 1000    // transactions read before the position is saved, at the beginning
	mostTx     = 20000   // and at most
	windowRows = 500_000 // rows read before the position is saved, about
	aheadPages = 3       // pages of changes that wait to be sent
	quietFor   = 30 * time.Minute
)

type source struct {
	db    *sql.DB
	ssh   *connect.Tunnel
	name  string // database
	zone  string // the server's time zone, "" when it cannot tell
	azure bool   // Azure SQL Database: no SQL Server Agent
	poll  time.Duration
}

func open(ctx context.Context, s connect.Settings) (connect.Source, error) {
	if err := s.Need("host", "database", "username", "password"); err != nil {
		return nil, err
	}
	cfg, err := config(s)
	if err != nil {
		return nil, err
	}
	port := s.Int("port", 0)
	if port <= 0 && s.Str("instance") != "" && s.Bool("ssh", false) {
		return nil, connect.Fatal(errors.New("a named instance is found over UDP, which an SSH tunnel cannot carry. Enter the port of the instance"))
	}
	tunnel, err := connect.OpenTunnel(ctx, s, s.Str("host"), cmp.Or(max(port, 0), 1433))
	if err != nil {
		return nil, err
	}
	to := mssql.NewConnectorConfig(cfg)
	if tunnel != nil {
		to.Dialer = tunnel
	} else if err := connect.Reachable(ctx, s.Str("host"), cmp.Or(max(port, 0), 1433)); err != nil {
		return nil, err
	} else {
		to.Dialer = connect.Dialer{Host: s.Str("host")}
	}
	db := sql.OpenDB(to)
	db.SetMaxOpenConns(readers + 3)
	db.SetConnMaxIdleTime(5 * time.Minute)
	src := &source{db: db, ssh: tunnel, poll: time.Duration(max(1, s.Int("poll_seconds", 2))) * time.Second}
	if err := src.greet(ctx); err != nil {
		src.Close()
		return nil, err
	}
	return src, nil
}

func config(s connect.Settings) (msdsn.Config, error) {
	q := url.Values{"database": {s.Str("database")}, "encrypt": {"true"}, "app name": {"dcraft-connect"}, "dial timeout": {"15"}}
	verify := s.Bool("verify_certificate", true)
	q.Set("trustservercertificate", strconv.FormatBool(!verify))
	at := url.URL{Scheme: "sqlserver", User: url.UserPassword(s.Str("username"), fmt.Sprint(s["password"])), Host: s.Str("host"), RawQuery: q.Encode()}
	if instance := s.Str("instance"); instance != "" {
		at.Path = instance // the SQL Server Browser tells its port
	}
	if port := s.Int("port", 0); port > 0 {
		at.Host += ":" + strconv.Itoa(port)
	} else if s.Str("instance") == "" {
		at.Host += ":1433"
	}
	cfg, err := msdsn.Parse(at.String())
	if err != nil { // the error itself could hold the password
		return cfg, connect.Fatal(errors.New("the host, port or instance is not valid"))
	}
	if ca := s.Str("ca_certificate"); ca != "" && verify {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(ca)) {
			return cfg, connect.Fatal(errors.New("the CA certificate is not in PEM format"))
		}
		cfg.TLSConfig.RootCAs = pool
	}
	return cfg, nil
}

func (s *source) greet(ctx context.Context) error {
	var major sql.NullInt64
	var edition int
	if err := s.db.QueryRowContext(ctx, `SELECT DB_NAME(), CONVERT(int, SERVERPROPERTY('ProductMajorVersion')), CONVERT(int, SERVERPROPERTY('EngineEdition'))`).
		Scan(&s.name, &major, &edition); err != nil {
		return explain(err)
	}
	s.azure = edition == 5
	if !s.azure && edition != 8 && major.Valid && major.Int64 < 13 {
		return connect.Fatal(errors.New("this SQL Server is too old. Version 2016 or newer is needed"))
	}
	// From SQL Server 2022 on. Older ones only tell their present distance from UTC.
	if err := s.db.QueryRowContext(ctx, `SELECT CURRENT_TIMEZONE_ID()`).Scan(&s.zone); err != nil {
		var e mssql.Error
		if !errors.As(err, &e) {
			return explain(err)
		}
		s.zone = ""
	}
	return nil
}

func (s *source) Close() error { return errors.Join(s.db.Close(), s.ssh.Close()) }

// Check tests the login, the settings of the database and the rights on every captured table.
func (s *source) Check(ctx context.Context) error {
	_, quiet, err := s.newest(ctx)
	if err != nil {
		return err
	}
	if quiet > quietFor {
		return s.stopped(quiet)
	}
	tables, err := s.tables(ctx, 0)
	if err != nil {
		return err
	}
	if len(tables) == 0 {
		return connect.Fatal(errors.New("no table is captured yet, or this login may not see any. For each table, a db_owner runs: " +
			"EXEC sys.sp_cdc_enable_table @source_schema = N'dbo', @source_name = N'<table>', @role_name = NULL, @supports_net_changes = 0. " +
			"The login also needs: GRANT SELECT ON SCHEMA::dbo TO [" + s.user(ctx) + "]"))
	}
	var refused []string
	for _, t := range tables {
		if t.readable {
			return nil // tables this login may not read are simply not offered
		}
		refused = append(refused, t.quoted())
	}
	slices.Sort(refused)
	return connect.Fatal(fmt.Errorf("the login may read none of the captured tables. Run for each that should be copied: GRANT SELECT ON %s TO [%s]", refused[0], s.user(ctx)))
}

func (s *source) user(ctx context.Context) string {
	var name string
	if s.db.QueryRowContext(ctx, `SELECT USER_NAME()`).Scan(&name) != nil {
		return "the login"
	}
	return name
}

// newest returns the last position that SQL Server has captured, and how old it is.
func (s *source) newest(ctx context.Context) (lsn, time.Duration, error) {
	var on bool
	var may sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT is_cdc_enabled, HAS_PERMS_BY_NAME('cdc', 'SCHEMA', 'SELECT') FROM sys.databases WHERE database_id = DB_ID()`).Scan(&on, &may); err != nil {
		return lsn{}, 0, explain(err)
	}
	if !on {
		return lsn{}, 0, connect.Fatal(fmt.Errorf("change data capture is off in the database %s. A sysadmin (on Azure SQL a db_owner) runs in it: EXEC sys.sp_cdc_enable_db", s.name))
	}
	if may.Int64 != 1 {
		return lsn{}, 0, connect.Fatal(fmt.Errorf("the login may not read the captured changes. Run in the database %s: GRANT SELECT ON SCHEMA::cdc TO [%s]", s.name, s.user(ctx)))
	}
	var raw []byte
	var quiet sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT sys.fn_cdc_get_max_lsn(), (SELECT TOP (1) DATEDIFF(SECOND, tran_end_time, GETDATE()) FROM cdc.lsn_time_mapping ORDER BY start_lsn DESC)`).Scan(&raw, &quiet)
	if err != nil {
		return lsn{}, 0, explain(err)
	}
	at, ok := lsnOf(raw)
	if !ok {
		return lsn{}, 0, connect.Fatal(errors.New("SQL Server has not captured anything yet." + s.jobs()))
	}
	return at, time.Duration(quiet.Int64) * time.Second, nil
}

// stopped is the error for a capture job that stands still. Even without changes SQL Server
// writes an entry every few minutes.
func (s *source) stopped(quiet time.Duration) error {
	return connect.Fatal(fmt.Errorf("the last thing SQL Server captured is %d minutes old.%s", int(quiet.Minutes()), s.jobs()))
}

func (s *source) jobs() string {
	if s.azure {
		return " Enable change data capture for a table, wait a minute and try again"
	}
	return " Check that SQL Server Agent is running and that its job cdc." + s.name + "_capture runs without errors"
}

func number(err error) int32 {
	var e mssql.Error
	if errors.As(err, &e) {
		return e.Number
	}
	return 0
}

// explain keeps the text of an error only where it cannot hold values from rows.
func explain(err error) error {
	if err == nil || errors.Is(err, context.Canceled) {
		return err
	}
	switch n := number(err); n {
	case 0:
		var auth x509.UnknownAuthorityError
		var host x509.HostnameError
		if errors.As(err, &auth) || errors.As(err, &host) || strings.Contains(err.Error(), "x509:") {
			return connect.Fatal(fmt.Errorf("the server's certificate could not be verified: %w. Enter its CA certificate, or switch the check off for a network you trust", err))
		}
		return fmt.Errorf("SQL Server cannot be reached: %w", err)
	case 18456, 18470, 18486, 18487, 18488:
		return connect.Fatal(errors.New("SQL Server refused the login. Check the user name and password"))
	case 4060:
		return connect.Fatal(errors.New("the login may not open this database, or it does not exist. Run in it: CREATE USER [<login>] FOR LOGIN [<login>]"))
	case 207, 208, 229, 230, 297, 300, 916:
		return connect.Fatal(fmt.Errorf("SQL Server error %d: %w", n, err)) // these name objects, not values
	case 1205:
		return errors.New("SQL Server chose this read as the victim of a deadlock")
	default:
		return fmt.Errorf("SQL Server error %d. Its text is left out, because it can hold values from rows", n)
	}
}
