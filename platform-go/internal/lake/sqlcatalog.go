package lake

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"strings"
	"time"

	"dcraft/platform/internal/netguard"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog"
	icesql "github.com/apache/iceberg-go/catalog/sql"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// openSQLCatalog opens a catalog whose list of tables is in PostgreSQL or MySQL, the way PyIceberg's "sql" catalog
// and Iceberg's JDBC catalog keep it. The name is part of every row: another name shows other tables.
func openSQLCatalog(ctx context.Context, name, uri string, props iceberg.Properties, reg *iceio.Registry) (catalog.Catalog, error) {
	db, dialect, err := openSQL(uri)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(8)
	db.SetConnMaxIdleTime(5 * time.Minute)
	db.SetConnMaxLifetime(30 * time.Minute)
	open := func() (catalog.Catalog, error) {
		return icesql.NewCatalog(ctx, name, db, dialect, props, icesql.WithIORegistry(reg))
	}
	cat, err := open()
	if err != nil { // the login may not be allowed to create tables, although they are there
		props["init_catalog_tables"] = "false"
		again, second := open()
		if second == nil {
			if _, second = again.ListNamespaces(ctx, nil); second == nil {
				return again, nil
			}
		}
		_ = db.Close()
		return nil, err
	}
	return cat, nil
}

var errSQLAddress = errors.New("the address of the SQL catalog cannot be read. Use postgresql://user:password@host:5432/database or mysql://user:password@host:3306/database")

// openSQL takes the addresses that SQLAlchemy uses, such as postgresql+psycopg2://user:password@host/db. Errors
// never repeat the address, because it holds the password.
func openSQL(uri string) (*sql.DB, icesql.SupportedDialect, error) {
	at, err := url.Parse(uri)
	if err != nil || at.Host == "" || strings.Trim(at.Path, "/") == "" {
		return nil, "", errSQLAddress
	}
	kind, _, _ := strings.Cut(strings.ToLower(at.Scheme), "+")
	switch kind {
	case "postgres", "postgresql":
		for key := range at.Query() { // others could name another server or files of this machine
			if key != "sslmode" && key != "connect_timeout" && key != "application_name" {
				return nil, "", errors.New("the address of the SQL catalog has an option that is not supported for PostgreSQL: only sslmode, connect_timeout and application_name are")
			}
		}
		at.Scheme = "postgres"
		cfg, err := pgx.ParseConfig(at.String())
		if err != nil {
			return nil, "", errSQLAddress
		}
		cfg.ConnectTimeout, cfg.DialFunc = 15*time.Second, netguard.Dial
		cfg.LookupFunc = func(_ context.Context, host string) ([]string, error) { return []string{host}, nil } // Dial does it
		return stdlib.OpenDB(*cfg), icesql.Postgres, nil
	case "mysql", "mariadb":
		cfg := mysql.NewConfig()
		cfg.DialFunc = netguard.Dial
		cfg.Net, cfg.Addr, cfg.DBName = "tcp", at.Host, strings.Trim(at.Path, "/")
		if at.Port() == "" {
			cfg.Addr += ":3306"
		}
		cfg.User = at.User.Username()
		cfg.Passwd, _ = at.User.Password()
		cfg.Timeout, cfg.ReadTimeout, cfg.WriteTimeout = 15*time.Second, time.Minute, time.Minute
		for key := range at.Query() {
			switch v := strings.ToLower(at.Query().Get(key)); {
			case key == "charset":
			case key == "ssl_mode" && v == "disabled", key == "ssl" && v == "false":
			case key == "ssl_mode" && (v == "verify_identity" || v == "required"), key == "ssl" && v == "true":
				cfg.TLSConfig = "true" // the server's certificate is checked against the known authorities
			default:
				return nil, "", errors.New("the address of the SQL catalog has an option that is not supported for MySQL: only charset, ssl and ssl_mode are")
			}
		}
		conn, err := mysql.NewConnector(cfg)
		if err != nil {
			return nil, "", errSQLAddress
		}
		return sql.OpenDB(conn), icesql.MySQL, nil
	}
	return nil, "", errors.New("the SQL catalog must be in PostgreSQL, MySQL or MariaDB. Others, such as SQLite, cannot be shared safely by several writers")
}
