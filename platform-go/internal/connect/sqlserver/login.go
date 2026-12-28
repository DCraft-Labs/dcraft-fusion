package sqlserver

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"io"

	mssql "github.com/microsoft/go-mssqldb"

	"dcraft/platform/internal/connect"
)

// Database opens the database without the rights that reading its changes needs. Close both.
func Database(ctx context.Context, s connect.Settings) (*sql.DB, io.Closer, error) {
	if err := s.Need("host", "database", "username", "password"); err != nil {
		return nil, nil, err
	}
	cfg, err := config(s)
	if err != nil {
		return nil, nil, err
	}
	port := s.Int("port", 0)
	if port <= 0 && s.Str("instance") != "" && s.Bool("ssh", false) {
		return nil, nil, connect.Fatal(errors.New("a named instance cannot be found through an SSH tunnel. Enter the port of the instance"))
	}
	port = cmp.Or(max(port, 0), 1433)
	tunnel, err := connect.OpenTunnel(ctx, s, s.Str("host"), port)
	if err != nil {
		return nil, nil, err
	}
	to := mssql.NewConnectorConfig(cfg)
	if to.Dialer = (connect.Dialer{Host: s.Str("host")}); tunnel != nil {
		to.Dialer = tunnel
	} else if err := connect.Reachable(ctx, s.Str("host"), port); err != nil {
		return nil, nil, err
	}
	return sql.OpenDB(to), tunnel, nil
}
