package outside

import (
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	mssql "github.com/microsoft/go-mssqldb"
	"github.com/sijms/go-ora/v2/network"

	"dcraft/platform/internal/erase"
	"dcraft/platform/internal/person"
	"dcraft/platform/internal/worker"
)

var kinds = []struct {
	kind string
	re   *regexp.Regexp
}{
	{"text", regexp.MustCompile(`^(text|citext|character|varchar|char|bpchar|nvarchar|nchar|ntext|tinytext|mediumtext|longtext|enum|varchar2|nvarchar2|name)\b`)},
	{"number", regexp.MustCompile(`^(smallint|integer|int|bigint|tinyint|mediumint|numeric|decimal|number|float|double|real)\b`)},
	{"uuid", regexp.MustCompile(`^(uuid|uniqueidentifier)\b`)},
	{"bytes", regexp.MustCompile(`^(bytea|binary|varbinary|raw)\b`)},
}

// kindOf sorts the types of all databases into those a person can be found by. "" is none of them.
func kindOf(typ string) string {
	if strings.HasSuffix(typ, "[]") {
		return ""
	}
	for _, k := range kinds {
		if k.re.MatchString(typ) {
			return k.kind
		}
	}
	return ""
}

// nobody is a condition that is never true, for a person who cannot stand in a column of this type.
const nobody = "1 = 0"

// person is the condition that a column holds the person, in any way an ID can be written.
func (s *sqlSystem) person(t *table, alias string, who erase.Person, args *[]any) string {
	column, out := alias+"."+s.d.quote(t.column), []string{}
	add := func(v any, form string) {
		*args = append(*args, v)
		out = append(out, fmt.Sprintf(form, s.d.arg(len(*args))))
	}
	values := who.Values()
	switch kindOf(t.typ) {
	case "text":
		for _, v := range values {
			add(v, "%s")
		}
		column = fmt.Sprintf(s.d.text, column)
	case "number":
		for _, v := range values {
			if n, ok := person.PlainNumber(v); ok && !slices.Contains(out, n) {
				out = append(out, n) // only digits, a sign and a point
			}
		}
	case "uuid":
		for _, v := range values {
			if len(v) == 36 && v == person.Normal(v) && isUUID(v) {
				add(v, map[string]string{"postgres": "%s::uuid", "sqlserver": "CONVERT(uniqueidentifier, %s)"}[s.place.Kind]+map[bool]string{true: "%s"}[s.place.Kind == "mysql"])
			}
		}
	case "bytes":
		for _, b := range asBytes(values) {
			add(b, "%s")
		}
	}
	if len(out) == 0 {
		return nobody
	}
	return column + " IN (" + strings.Join(out, ", ") + ")"
}

func isUUID(v string) bool {
	b, err := hex.DecodeString(strings.ReplaceAll(v, "-", ""))
	return err == nil && len(b) == 16
}

// asBytes gives the ways the values can stand in a binary column: as text, and a UUID in the orders of bytes that
// the package person knows.
func asBytes(values []string) (out [][]byte) {
	have := map[string]bool{}
	add := func(b []byte) {
		if !have[string(b)] {
			have[string(b)] = true
			out = append(out, b)
		}
	}
	for _, v := range values {
		add([]byte(v))
		if len(v) != 36 || !isUUID(v) {
			continue
		}
		b, _ := hex.DecodeString(strings.ReplaceAll(v, "-", ""))
		add(b)
		for _, orders := range [][]int{
			{6, 7, 4, 5, 0, 1, 2, 3, 8, 9, 10, 11, 12, 13, 14, 15}, // UUID_TO_BIN(id, 1) of MySQL
			{3, 2, 1, 0, 5, 4, 7, 6, 8, 9, 10, 11, 12, 13, 14, 15}, // .NET
			{7, 6, 5, 4, 3, 2, 1, 0, 15, 14, 13, 12, 11, 10, 9, 8}, // old MongoDB drivers for Java
		} {
			other := make([]byte, 16)
			for i, from := range orders {
				other[i] = b[from]
			}
			add(other)
		}
	}
	return out
}

// numbers of errors that a second try cannot change: no right, no login, no such thing, a foreign key that forbids it.
var final = map[string][]string{
	"mysql":     {"1044", "1045", "1142", "1143", "1146", "1054", "1451", "1290"},
	"sqlserver": {"229", "230", "18456", "4060", "208", "207", "547", "3906"},
	"oracle":    {"942", "1031", "1017", "28000", "2292", "904", "16000"},
}

// explain keeps the number of an error and drops the text of the server, which may quote a row.
func (s *sqlSystem) explain(err error) error {
	var pg *pgconn.PgError
	var my *mysql.MySQLError
	var ms mssql.Error
	var ora *network.OracleError
	number, forbids := "", ""
	switch {
	case err == nil:
		return nil
	case errors.As(err, &pg):
		text := fmt.Errorf("PostgreSQL refused it with the error %s", pg.Code)
		switch {
		case pg.Code == "23503" || pg.Code == "23001":
			return worker.Permanent(fmt.Errorf("the foreign key %s of another table forbids it", pg.ConstraintName))
		case pg.Code == "55P03" || pg.Code == "57014":
			return errors.New("the database took too long, or another program has locked the rows")
		case strings.HasPrefix(pg.Code, "28") || strings.HasPrefix(pg.Code, "42") || strings.HasPrefix(pg.Code, "3D") || pg.Code == "25006":
			return worker.Permanent(text)
		}
		return text
	case errors.As(err, &my):
		number, forbids = fmt.Sprint(my.Number), "1451"
	case errors.As(err, &ms):
		number, forbids = fmt.Sprint(ms.Number), "547"
	case errors.As(err, &ora):
		number, forbids = fmt.Sprint(ora.ErrCode), "2292"
	case errors.Is(err, driver.ErrBadConn):
		return errors.New("the connection to the database broke")
	default:
		return s.clean(err)
	}
	if number == forbids {
		return worker.Permanent(errors.New("a foreign key of another table forbids it"))
	}
	err = fmt.Errorf("the database refused it with the error %s", number)
	if slices.Contains(final[s.place.Kind], number) {
		return worker.Permanent(err)
	}
	return err
}
