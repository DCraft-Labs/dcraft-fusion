package main

import (
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/apache/iceberg-go/catalog"
	icesql "github.com/apache/iceberg-go/catalog/sql"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"
)

// sqlCatalog adds commits of several tables to iceberg-go's SQL catalog: it moves all rows of the list of tables in one
// database transaction.
type sqlCatalog struct {
	catalog.Catalog
	name    string
	db      *sql.DB
	dialect icesql.SupportedDialect
}

func newSQLCatalog(cat catalog.Catalog, name, uri string) (catalog.Catalog, error) {
	db, dialect, err := openSQL(uri)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // there is one committer
	db.SetMaxIdleConns(1)
	db.SetConnMaxIdleTime(5 * time.Minute)
	return &sqlCatalog{cat, name, db, dialect}, nil
}

func (c *sqlCatalog) Unwrap() catalog.Catalog { return c.Catalog }

type sqlMove struct{ namespace, name, from, to string }

func (c *sqlCatalog) CommitTransaction(ctx context.Context, commits []table.TableCommit) error {
	if len(commits) == 0 {
		return catalog.ErrEmptyCommitList
	}
	moves := make([]sqlMove, 0, len(commits))
	for _, change := range commits {
		m, err := c.write(ctx, change)
		if err != nil {
			return fmt.Errorf("%s: %w", strings.Join(change.Identifier, "."), err)
		}
		if m.to != m.from {
			moves = append(moves, m)
		}
	}
	// Always in the same order, so that two writers never wait for each other.
	slices.SortFunc(moves, func(a, b sqlMove) int { return strings.Compare(a.namespace+"\x00"+a.name, b.namespace+"\x00"+b.name) })
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	set := "UPDATE iceberg_tables SET metadata_location = ?, previous_metadata_location = ? WHERE catalog_name = ? AND table_namespace = ? AND table_name = ? AND metadata_location = ?"
	if c.dialect == icesql.Postgres {
		for n := 1; strings.Contains(set, "?"); n++ {
			set = strings.Replace(set, "?", "$"+strconv.Itoa(n), 1)
		}
	}
	for _, m := range moves {
		res, err := tx.ExecContext(ctx, set, m.to, m.from, c.name, m.namespace, m.name, m.from)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("%w: another writer changed %s.%s first", table.ErrCommitFailed, m.namespace, m.name)
		}
	}
	return tx.Commit()
}

// write writes the new metadata file of one table. Nobody sees it before the list of tables names it.
func (c *sqlCatalog) write(ctx context.Context, change table.TableCommit) (sqlMove, error) {
	namespace := catalog.NamespaceFromIdent(change.Identifier)
	m := sqlMove{namespace: strings.Join(namespace, "."), name: catalog.ObjectNameFromIdent(change.Identifier)}
	if len(namespace) != 1 {
		return m, fmt.Errorf("%w: the schema has several levels", errNoOneStep)
	}
	now, err := c.LoadTable(ctx, change.Identifier)
	if err != nil {
		return m, err
	}
	for _, r := range change.Requirements {
		if err := r.Validate(now.Metadata()); err != nil {
			return m, fmt.Errorf("%w: %w", table.ErrCommitFailed, err)
		}
	}
	m.from = now.MetadataLocation()
	m.to = m.from
	meta, err := table.UpdateTableMetadata(now.Metadata(), change.Updates, m.from)
	if err != nil {
		return m, err
	}
	if meta.Equals(now.Metadata()) {
		return m, nil
	}
	number, _, _ := strings.Cut(strings.TrimPrefix(path.Base(m.from), "v"), "-")
	number, _, _ = strings.Cut(number, ".")
	version, err := strconv.Atoi(number)
	if err != nil {
		return m, fmt.Errorf("%w: the name of the table's metadata file has no number", errNoOneStep)
	}
	locations, err := table.LoadLocationProvider(meta.Location(), meta.Properties())
	if err != nil {
		return m, err
	}
	if m.to, err = locations.NewTableMetadataFileLocation(version + 1); err != nil {
		return m, err
	}
	fs, err := now.FS(ctx)
	if err != nil {
		return m, err
	}
	out, ok := fs.(iceio.WriteFileIO)
	if !ok {
		return m, errors.New("the storage cannot be written")
	}
	return m, writeMetadata(ctx, out, m.to, meta)
}

func writeMetadata(ctx context.Context, fs iceio.WriteFileIO, to string, meta table.Metadata) (err error) {
	codec := meta.Properties().Get(table.MetadataCompressionKey, table.MetadataCompressionDefault)
	if codec != table.MetadataCompressionCodecNone && codec != table.MetadataCompressionCodecGzip {
		return fmt.Errorf("%w: the table's metadata files are compressed as %s", errNoOneStep, codec)
	}
	file, err := fs.Create(ctx, to)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	var out io.Writer = file
	if codec == table.MetadataCompressionCodecGzip {
		z := gzip.NewWriter(file)
		defer func() { err = errors.Join(err, z.Close()) }()
		out = z
	}
	return json.NewEncoder(out).Encode(meta)
}
