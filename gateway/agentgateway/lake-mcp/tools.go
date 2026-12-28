package main

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	defaultRows = 200
	mostRows    = 2000
	queryTime   = 2 * time.Minute
)

type queryInput struct {
	SQL     string `json:"sql" jsonschema:"one SELECT statement in Trino SQL, with every table written as iceberg.schema.table"`
	MaxRows int    `json:"max_rows,omitempty" jsonschema:"most rows to return, 200 when left out and never more than 2000"`
}

type describeInput struct {
	Table string `json:"table" jsonschema:"the table, written as schema.table"`
}

// The cleaner in policyd knows the "columns" and "rows" shape.
type table struct {
	Columns   []column `json:"columns"`
	Rows      [][]any  `json:"rows"`
	Truncated bool     `json:"truncated" jsonschema:"true when there were more rows"`
}

type column struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

func newServer(flux *queryFlux) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "lake", Version: "1.0.0"}, nil)
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true}
	mcp.AddTool(s, &mcp.Tool{
		Name: "query", Annotations: readOnly,
		Description: "Run one SELECT on the lake. You see only the tables, columns and rows you are allowed to see. " +
			"Table functions, metadata tables, prepared statements and writes are refused.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in queryInput) (*mcp.CallToolResult, *table, error) {
		rows := in.MaxRows
		if rows <= 0 {
			rows = defaultRows
		}
		return ask(ctx, flux, req, in.SQL, min(rows, mostRows))
	})
	mcp.AddTool(s, &mcp.Tool{
		Name: "describe_table", Annotations: readOnly,
		Description: "List the columns of one table and their types. Returns no rows.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in describeInput) (*mcp.CallToolResult, *table, error) {
		name, err := quoted(in.Table)
		if err != nil {
			return nil, nil, err
		}
		// A SELECT, not DESCRIBE: QueryFlux checks the rules only for SELECT.
		return ask(ctx, flux, req, "SELECT * FROM "+name+" LIMIT 0", 0)
	})
	return s
}

func ask(ctx context.Context, flux *queryFlux, req *mcp.CallToolRequest, sql string, rows int) (*mcp.CallToolResult, *table, error) {
	if req.Extra == nil {
		return nil, nil, errors.New("no sign-in token")
	}
	if strings.TrimSpace(sql) == "" {
		return nil, nil, errors.New("sql is empty")
	}
	ctx, cancel := context.WithTimeout(ctx, queryTime)
	defer cancel()
	out, err := flux.query(ctx, req.Extra.Header.Get("Authorization"), sql, rows)
	return nil, out, err
}

const catalog = "iceberg" // the only one QueryFlux lets anyone read

var tableName = regexp.MustCompile(`^(?:(?i:` + catalog + `)\.)?([A-Za-z0-9_\-]+)\.([A-Za-z0-9_\-]+)$`)

func quoted(name string) (string, error) {
	parts := tableName.FindStringSubmatch(name)
	if parts == nil {
		return "", errors.New("write the table as schema.table")
	}
	return `"` + catalog + `"."` + parts[1] + `"."` + parts[2] + `"`, nil
}
