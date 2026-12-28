package oracle

import (
	"context"
	"database/sql"
	"io"
	"strings"

	"dcraft/platform/internal/connect"
)

// Database opens the database that has the tables, without the rights that reading its log needs. An account of
// the pluggable database can be used with the service name of that database and no "pdb". Close both.
func Database(ctx context.Context, s connect.Settings) (*sql.DB, io.Closer, error) {
	if err := s.Need("host", "service_name", "username", "password"); err != nil {
		return nil, nil, err
	}
	pdb := strings.ToUpper(s.Str("pdb"))
	tunnel, err := connect.OpenTunnel(ctx, s, s.Str("host"), s.Int("port", 1521))
	if err != nil {
		return nil, nil, err
	}
	if tunnel == nil {
		if err := connect.Reachable(ctx, s.Str("host"), s.Int("port", 1521)); err != nil {
			return nil, nil, err
		}
	}
	c, err := connector(s, pdb, tunnel, atOnce)
	if err != nil {
		tunnel.Close()
		return nil, nil, err
	}
	return sql.OpenDB(c), tunnel, nil
}
