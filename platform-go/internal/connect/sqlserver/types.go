package sqlserver

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	mssql "github.com/microsoft/go-mssqldb"

	"dcraft/platform/internal/connect"
)

// column is a column as SQL Server describes it.
type column struct {
	id               int64  // stays when the column is renamed
	name, kind       string // kind is the base type in lower case
	length           int    // bytes, -1 for max
	precision, scale int
	nullable         bool
	computed         bool
	encrypted        bool // Always Encrypted: only a client with the key can read it
	collation        string
}

func quote(name string) string { return "[" + strings.ReplaceAll(name, "]", "]]") + "]" }

// describe gives the type in our words. ok is false for a type that cannot be read.
func (c column) describe() (connect.Column, bool) {
	out := connect.Column{Name: c.name, Nullable: c.nullable, Type: connect.String}
	if c.encrypted {
		return out, false
	}
	decimal := func(p, s int) { out.Type, out.Precision, out.Scale = connect.Decimal, &p, &s }
	switch c.kind {
	case "bit":
		out.Type = connect.Boolean
	case "tinyint", "smallint", "int":
		out.Type = connect.Int
	case "bigint":
		out.Type = connect.Long
	case "decimal", "numeric":
		decimal(c.precision, c.scale)
	case "money":
		decimal(19, 4)
	case "smallmoney":
		decimal(10, 4)
	case "real":
		out.Type = connect.Float
	case "float":
		out.Type = connect.Double
	case "date":
		out.Type = connect.Date
	case "time":
		out.Type = connect.Time
	case "datetime", "smalldatetime", "datetime2":
		out.Type = connect.Timestamp
	case "datetimeoffset":
		out.Type = connect.Timestamptz
	case "binary", "varbinary", "image", "timestamp", "rowversion", "geography", "geometry":
		out.Type = connect.Binary
	case "char", "varchar", "nchar", "nvarchar", "text", "ntext", "xml", "uniqueidentifier", "hierarchyid", "sql_variant", "json", "vector":
	default:
		return out, false
	}
	return out, true
}

// read is the SQL that reads the column. Types without an exact form in the driver become text,
// spatial ones the standard binary form (WKB with Z and M, without the SRID).
func (c column) read() string {
	q := quote(c.name)
	switch c.kind {
	case "hierarchyid":
		return q + ".ToString()"
	case "geography", "geometry":
		return q + ".AsBinaryZM()"
	case "json", "vector":
		return "CAST(" + q + " AS nvarchar(max))"
	case "sql_variant":
		return "CASE CONVERT(nvarchar(128), SQL_VARIANT_PROPERTY(" + q + ", 'BaseType'))" +
			" WHEN 'float' THEN CONVERT(nvarchar(4000), CONVERT(float, " + q + "), 3)" +
			" WHEN 'real' THEN CONVERT(nvarchar(4000), CONVERT(real, " + q + "), 3)" +
			" WHEN 'money' THEN CONVERT(nvarchar(4000), CONVERT(money, " + q + "), 2)" +
			" WHEN 'smallmoney' THEN CONVERT(nvarchar(4000), CONVERT(money, " + q + "), 2)" +
			" WHEN 'binary' THEN CONVERT(nvarchar(max), CONVERT(varbinary(8000), " + q + "), 1)" +
			" WHEN 'varbinary' THEN CONVERT(nvarchar(max), CONVERT(varbinary(8000), " + q + "), 1)" +
			" WHEN 'datetime' THEN CONVERT(nvarchar(4000), CONVERT(datetime, " + q + "), 126)" +
			" WHEN 'smalldatetime' THEN CONVERT(nvarchar(4000), CONVERT(smalldatetime, " + q + "), 126)" +
			" WHEN 'datetime2' THEN CONVERT(nvarchar(4000), CONVERT(datetime2, " + q + "), 126)" +
			" WHEN 'datetimeoffset' THEN CONVERT(nvarchar(4000), CONVERT(datetimeoffset, " + q + "), 126)" +
			" ELSE CONVERT(nvarchar(4000), " + q + ") END"
	}
	return q
}

// param is the SQL that turns the text of a key back into exactly the column's type. A wider
// type would compare differently: datetime against datetime2 can skip rows or repeat them.
func (c column) param(n int) (string, bool) {
	p := "@p" + strconv.Itoa(n)
	as := func(kind string, style int) (string, bool) {
		if style < 0 {
			return "CONVERT(" + kind + ", " + p + ")", true
		}
		return fmt.Sprintf("CONVERT(%s, %s, %d)", kind, p, style), true
	}
	switch c.kind {
	case "bit", "tinyint", "smallint", "int", "bigint", "uniqueidentifier", "hierarchyid":
		return as(c.kind, -1)
	case "money", "smallmoney", "float", "real":
		return as(c.kind, -1)
	case "decimal", "numeric":
		return as(fmt.Sprintf("decimal(%d,%d)", c.precision, c.scale), -1)
	case "date", "datetime", "smalldatetime":
		return as(c.kind, 126)
	case "datetime2":
		return as(fmt.Sprintf("datetime2(%d)", c.scale), 126)
	case "time":
		return as(fmt.Sprintf("time(%d)", c.scale), 121)
	case "datetimeoffset":
		return as(fmt.Sprintf("datetimeoffset(%d)", c.scale), 127)
	case "binary", "varbinary":
		return as(fmt.Sprintf("varbinary(%d)", c.length), 1)
	case "timestamp", "rowversion":
		return as("varbinary(8)", 1)
	case "char", "varchar", "nchar", "nvarchar":
		if c.length < 1 || !plain(c.collation) {
			return "", false
		}
		n := c.length
		if c.kind[0] == 'n' {
			n /= 2
		}
		return fmt.Sprintf("CONVERT(%s(%d), %s COLLATE %s)", c.kind, n, p, c.collation), true
	}
	return "", false
}

// plain reports whether a collation name can stand in a query without quotes.
func plain(s string) bool {
	return s != "" && strings.Trim(s, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_") == ""
}

// value turns what the driver returned into the form of contract/README.md. kind is the type the
// server reports for the result, which can be older than the table while a change of it is captured.
func value(v any, kind string) (any, error) {
	switch v := v.(type) {
	case nil, bool, int64, float64, string:
		return v, nil
	case []byte:
		switch kind {
		case "DECIMAL", "MONEY", "SMALLMONEY":
			return string(v), nil
		case "UNIQUEIDENTIFIER":
			var id mssql.UniqueIdentifier
			if err := id.Scan(v); err != nil {
				return nil, fmt.Errorf("a uniqueidentifier has %d bytes", len(v))
			}
			return id.String(), nil
		case "BINARY", "VARBINARY", "IMAGE":
			return base64.StdEncoding.EncodeToString(v), nil
		}
	case time.Time:
		switch kind {
		case "DATE":
			return v.Format(time.DateOnly), nil
		case "TIME":
			return v.Format("15:04:05.999999999"), nil
		case "DATETIME", "SMALLDATETIME", "DATETIME2":
			return v.Format("2006-01-02T15:04:05.999999999"), nil
		case "DATETIMEOFFSET":
			return v.UTC().Format("2006-01-02T15:04:05.999999999Z"), nil
		}
	}
	return nil, fmt.Errorf("the type %s cannot be read (%T)", kind, v)
}

// keyText is the text of a key value for param.
func keyText(v any, kind string) (string, error) {
	switch raw := v.(type) {
	case []byte:
		if kind == "BINARY" || kind == "VARBINARY" {
			return "0x" + hex.EncodeToString(raw), nil
		}
	case bool:
		if raw {
			return "1", nil
		}
		return "0", nil
	case float64:
		return strconv.FormatFloat(raw, 'g', -1, 64), nil
	}
	out, err := value(v, kind)
	if err != nil {
		return "", err
	}
	if out == nil {
		return "", fmt.Errorf("a key column has no value")
	}
	return fmt.Sprint(out), nil
}
