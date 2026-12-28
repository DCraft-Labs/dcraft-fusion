// Package oracle reads Oracle through LogMiner, which Oracle has built in.
//
// LogMiner is only asked which keys changed and when their transaction was committed. The rows
// themselves are then read from the table. That way every type arrives exactly, also large objects
// and XML, and a change that a transaction took back does no harm. In exchange, several quick
// changes of one row can arrive as one.
package oracle

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	ora "github.com/sijms/go-ora/v2"
	"github.com/sijms/go-ora/v2/network"

	"dcraft/platform/internal/connect"
)

func init() { connect.RegisterSource("oracle", open) }

const (
	pageRows  = 5000    // rows of a first load per query
	pageBytes = 8 << 20 // a page also ends here, so that large rows do not fill the memory
	patience  = 1800    // seconds that Oracle may stay silent, for example while it reads old logs
)

type source struct {
	mine *sql.DB // the whole database, or the root of a container database: only it can read the log
	data *sql.DB // where the tables are
	ssh  *connect.Tunnel
	pdb  string // "" without containers
	user string
	poll time.Duration

	charset   string // of the database that has the tables
	dbid      string
	resetlogs string // changes when the database is opened as of an earlier time
	forced    bool   // every change is logged, also of NOLOGGING tables
	allKeys   bool   // supplemental logging of primary keys is on for all tables
	allCols   bool
	archives  bool
	minimal   bool
	mode      string // READ WRITE for a primary
	ownUndo   bool   // each container numbers its own transactions
}

func open(ctx context.Context, s connect.Settings) (connect.Source, error) {
	if err := s.Need("host", "service_name", "username", "password"); err != nil {
		return nil, err
	}
	src := &source{user: s.Str("username"), poll: time.Duration(max(1, s.Int("poll_seconds", 2))) * time.Second}
	if _, err := connector(s, "", nil, atOnce); err != nil {
		return nil, err
	}
	tunnel, err := connect.OpenTunnel(ctx, s, s.Str("host"), s.Int("port", 1521))
	if err != nil {
		return nil, err
	}
	src.ssh = tunnel
	if tunnel == nil {
		if err := connect.Reachable(ctx, s.Str("host"), s.Int("port", 1521)); err != nil {
			return nil, err
		}
	}
	root, err := connector(s, "", tunnel, linesAtOnce)
	if err != nil {
		tunnel.Close()
		return nil, err
	}
	src.mine = sql.OpenDB(root)
	src.mine.SetMaxOpenConns(miners + 1)
	pdb := s.Str("pdb")
	if strings.ContainsAny(pdb, "\"\x00") || len(pdb) > 128 {
		src.Close()
		return nil, connect.Fatal(errors.New("the name of the pluggable database is not valid"))
	}
	inside, err := connector(s, strings.ToUpper(pdb), tunnel, atOnce)
	if err != nil {
		src.Close()
		return nil, err
	}
	src.data = sql.OpenDB(inside)
	src.data.SetMaxOpenConns(lookers + 1)
	src.data.SetMaxIdleConns(lookers)
	for _, db := range []*sql.DB{src.mine, src.data} {
		db.SetConnMaxIdleTime(5 * time.Minute)
	}
	if err := src.greet(ctx, strings.ToUpper(s.Str("pdb"))); err != nil {
		src.Close()
		return nil, err
	}
	return src, nil
}

func (s *source) Close() error {
	if s.data != nil {
		s.data.Close()
	}
	return errors.Join(s.mine.Close(), s.ssh.Close())
}

// ready prepares every new session: texts of dates and numbers must not depend on the server.
type ready struct {
	driver.Connector
	pdb string
}

var session = "ALTER SESSION SET NLS_DATE_FORMAT = 'SYYYY-MM-DD HH24:MI:SS' NLS_TIMESTAMP_FORMAT = 'SYYYY-MM-DD HH24:MI:SS.FF9' " +
	"NLS_TIMESTAMP_TZ_FORMAT = 'SYYYY-MM-DD HH24:MI:SS.FF9 TZH:TZM' NLS_NUMERIC_CHARACTERS = '.,' NLS_SORT = BINARY NLS_COMP = BINARY TIME_ZONE = '+00:00'"

func (r ready) Connect(ctx context.Context) (driver.Conn, error) {
	c, err := r.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	statements := []string{session}
	if r.pdb != "" {
		statements = []string{"ALTER SESSION SET CONTAINER = " + quote(r.pdb), session}
	}
	for _, q := range statements {
		if _, err := c.(driver.ExecerContext).ExecContext(ctx, q, nil); err != nil {
			c.Close()
			return nil, err
		}
	}
	return c, nil
}

// So many rows come in one trip. Those of a table can be wide, a line of the log is not.
const atOnce, linesAtOnce = "1000", "3000"

func connector(s connect.Settings, pdb string, tunnel *connect.Tunnel, rows string) (driver.Connector, error) {
	port := s.Int("port", 1521)
	if port < 1 || port > 65535 || strings.ContainsAny(s.Str("host"), "/@?# ") {
		return nil, connect.Fatal(errors.New("the host or port is not valid"))
	}
	options := map[string]string{"PREFETCH_ROWS": rows, "CONNECT TIMEOUT": "15", "TIMEOUT": strconv.Itoa(patience), "PROGRAM": "dcraft-connect"}
	verify := s.Bool("verify_certificate", true)
	if s.Bool("tls", false) {
		options["SSL"], options["SSL VERIFY"] = "TRUE", strings.ToUpper(strconv.FormatBool(verify))
	}
	c := ora.NewConnector(ora.BuildUrl(s.Str("host"), port, s.Str("service_name"), s.Str("username"), fmt.Sprint(s["password"]), options))
	if ca := s.Str("ca_certificate"); ca != "" && verify && s.Bool("tls", false) {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(ca)) {
			return nil, connect.Fatal(errors.New("the CA certificate is not in PEM format"))
		}
		c.(*ora.OracleConnector).WithTLSConfig(&tls.Config{RootCAs: pool, ServerName: s.Str("host"), MinVersion: tls.VersionTLS12})
	}
	if tunnel != nil {
		c.(*ora.OracleConnector).Dialer(tunnel)
	} else {
		c.(*ora.OracleConnector).Dialer(connect.Dialer{})
	}
	return ready{c, pdb}, nil
}

// greet learns what kind of database this is.
func (s *source) greet(ctx context.Context, pdb string) error {
	var cdb, at string
	if err := s.mine.QueryRowContext(ctx, "SELECT SYS_CONTEXT('USERENV', 'CON_NAME') FROM DUAL").Scan(&at); err != nil {
		return explain(err)
	}
	var forced, keys, cols, mode, archives, minimal string
	err := s.mine.QueryRowContext(ctx, `SELECT CDB, TO_CHAR(DBID), TO_CHAR(RESETLOGS_CHANGE#), FORCE_LOGGING, SUPPLEMENTAL_LOG_DATA_PK, SUPPLEMENTAL_LOG_DATA_ALL, OPEN_MODE, LOG_MODE, SUPPLEMENTAL_LOG_DATA_MIN FROM V$DATABASE`).
		Scan(&cdb, &s.dbid, &s.resetlogs, &forced, &keys, &cols, &mode, &archives, &minimal)
	if code(err) == 942 || code(err) == 1031 {
		return s.refused([]string{"V$DATABASE"})
	}
	if code(err) == 904 {
		return connect.Fatal(errors.New("this Oracle database is too old. Version 12.1 or newer is needed"))
	}
	if err != nil {
		return explain(err)
	}
	s.forced, s.allKeys, s.allCols, s.mode = forced == "YES", keys == "YES", cols == "YES", mode
	s.archives, s.minimal = archives == "ARCHIVELOG", minimal != "NO"
	switch {
	case cdb == "YES" && at != "CDB$ROOT":
		return connect.Fatal(fmt.Errorf("the service belongs to the pluggable database %s. Enter the service name of the container database itself (its root), and %s as the pluggable database", at, at))
	case cdb == "YES" && pdb == "":
		return connect.Fatal(errors.New("this is a container database. Enter the name of the pluggable database that has the tables"))
	case cdb != "YES" && pdb != "":
		return connect.Fatal(errors.New("this database has no pluggable databases. Leave that field empty"))
	}
	s.pdb = pdb
	if pdb != "" {
		var undo string
		err := s.mine.QueryRowContext(ctx, "SELECT NVL(MAX(PROPERTY_VALUE), 'FALSE') FROM DATABASE_PROPERTIES WHERE PROPERTY_NAME = 'LOCAL_UNDO_ENABLED'").Scan(&undo)
		if err != nil {
			return explain(err)
		}
		s.ownUndo = undo == "TRUE"
	}
	return explain(s.data.QueryRowContext(ctx, "SELECT VALUE FROM NLS_DATABASE_PARAMETERS WHERE PARAMETER = 'NLS_CHARACTERSET'").Scan(&s.charset))
}

// grantee is the user name for a statement that a person can copy.
func (s *source) grantee() string { return strings.ToUpper(s.user) }

// container is what a grant needs in a container database, to work in all of them.
func (s *source) container() string {
	if s.pdb != "" || strings.HasPrefix(s.grantee(), "C##") {
		return " CONTAINER=ALL"
	}
	return ""
}

func (s *source) refused(views []string) error {
	var grants []string
	for _, v := range views {
		grants = append(grants, "GRANT SELECT ON SYS."+strings.Replace(v, "V$", "V_$", 1)+" TO "+s.grantee()+s.container())
	}
	return connect.Fatal(fmt.Errorf("the login has too few rights. As SYS run: %s", strings.Join(grants, "; ")))
}

func code(err error) int {
	var e *network.OracleError
	if errors.As(err, &e) {
		return e.ErrCode
	}
	return 0
}

// told is an error of our own: it says enough, and holds no values.
type told struct{ error }

func (t told) Unwrap() error { return t.error }

// explain keeps the text of an error only where it cannot hold values from rows.
func explain(err error) error {
	var own told
	if err == nil || errors.Is(err, context.Canceled) || errors.As(err, &own) {
		return err
	}
	switch n := code(err); n {
	case 0:
		var auth x509.UnknownAuthorityError
		var host x509.HostnameError
		if errors.As(err, &auth) || errors.As(err, &host) || strings.Contains(err.Error(), "x509:") {
			return connect.Fatal(fmt.Errorf("the server's certificate could not be verified: %w. Enter its CA certificate, or switch the check off for a network you trust", err))
		}
		return fmt.Errorf("Oracle cannot be reached, or the connection broke: %w", err)
	case 1017, 1005, 28000, 28001:
		return connect.Fatal(fmt.Errorf("Oracle refused the login (ORA-%05d). Check the user name and password, and that the account is neither locked nor expired", n))
	case 1045:
		return connect.Fatal(errors.New("the login may not connect. Run: GRANT CREATE SESSION TO it, in a container database with CONTAINER=ALL"))
	case 12514, 12505, 12516:
		return connect.Fatal(fmt.Errorf("Oracle's listener does not know this service name, or the database is not running (ORA-%05d)", n))
	case 65011:
		return connect.Fatal(errors.New("the pluggable database does not exist, or the login may not open it. Check the name, and that the login was created in the root with CONTAINER=ALL and has SET CONTAINER"))
	case 65054, 1109, 1219:
		return fmt.Errorf("the database is not open (ORA-%05d)", n)
	case 904, 942, 1031: // these name objects, not values
		return connect.Fatal(fmt.Errorf("Oracle refused a query: %w", err))
	default:
		return fmt.Errorf("Oracle error ORA-%05d. Its text is left out, because it can hold values from rows", n)
	}
}
