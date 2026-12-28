package scan

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"database/sql"
	"encoding/pem"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	bq "cloud.google.com/go/bigquery"
	sf "github.com/snowflakedb/gosnowflake/v2"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
)

// Snowflake reads the history of an account. The login needs the database role
// SNOWFLAKE.GOVERNANCE_VIEWER, and SNOWFLAKE.USAGE_VIEWER for the credits.
type Snowflake struct{ Account, User, Role, Warehouse, Key string }

// Credits come hours later and leave out the time in which a warehouse waits. See
// docs.snowflake.com: QUERY_HISTORY, QUERY_ATTRIBUTION_HISTORY, WAREHOUSE_METERING_HISTORY.
const snowflakeHistory = `SELECT q.start_time, LOWER(q.user_name), LEFT(q.query_text, 20000), q.total_elapsed_time / 1000, COALESCE(q.bytes_scanned, 0),
  a.credits_attributed_compute + COALESCE(a.credits_used_query_acceleration, 0), q.execution_status <> 'SUCCESS'
FROM snowflake.account_usage.query_history q
LEFT JOIN snowflake.account_usage.query_attribution_history a ON a.query_id = q.query_id AND a.start_time >= DATEADD(day, ?, CURRENT_TIMESTAMP())
WHERE q.start_time >= DATEADD(day, ?, CURRENT_TIMESTAMP()) AND q.warehouse_name IS NOT NULL AND q.end_time IS NOT NULL
ORDER BY q.start_time LIMIT 500000`

const snowflakeIdle = `SELECT SUM(credits_used_compute) - SUM(credits_attributed_compute_queries) FROM snowflake.account_usage.warehouse_metering_history
WHERE start_time >= DATEADD(day, ?, CURRENT_TIMESTAMP()) AND end_time <= DATEADD(hour, -6, CURRENT_TIMESTAMP()) AND warehouse_id > 0`

func (s Snowflake) open() (*sql.DB, error) {
	block, _ := pem.Decode([]byte(s.Key))
	if block == nil {
		return nil, errors.New("the private key is not in PEM format")
	}
	var key *rsa.PrivateKey
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		key, _ = k.(*rsa.PrivateKey)
	} else if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		key = k
	}
	if key == nil {
		return nil, errors.New("the private key is not an RSA key without a passphrase")
	}
	_ = sf.GetLogger().SetLogLevel("OFF") // it could log statements
	cfg := sf.Config{Account: strings.TrimSuffix(s.Account, ".snowflakecomputing.com"), User: s.User, Role: s.Role, Warehouse: s.Warehouse,
		Authenticator: sf.AuthTypeJwt, PrivateKey: key, LoginTimeout: time.Minute, Application: "dcraft"}
	dsn, err := sf.DSN(&cfg)
	if err != nil {
		return nil, errors.New("the Snowflake settings are not valid")
	}
	full, err := sf.ParseDSN(dsn)
	if err != nil {
		return nil, errors.New("the Snowflake settings are not valid")
	}
	return sql.OpenDB(sf.NewConnector(sf.SnowflakeDriver{}, *full)), nil
}

func (s Snowflake) Scan(ctx context.Context, days int, price float64) (*Report, error) {
	db, err := s.open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	h := &History{Engine: "snowflake", Unit: "credits", Price: price}
	if err := readSnowflake(ctx, db, days, h); err != nil {
		return nil, err
	}
	return h.Report("Snowflake account " + s.Account), nil
}

func readSnowflake(ctx context.Context, db *sql.DB, days int, h *History) error {
	rows, err := db.QueryContext(ctx, snowflakeHistory, -days, -days)
	if err != nil {
		return snowflakeSays(err)
	}
	defer rows.Close()
	for rows.Next() {
		var q Query
		var units sql.NullFloat64
		if err := rows.Scan(&q.At, &q.User, &q.SQL, &q.Seconds, &q.Bytes, &units, &q.Failed); err != nil {
			return errors.New("the query history has another form than expected")
		}
		if units.Valid {
			q.Units = &units.Float64
		}
		h.Add(q)
	}
	if err := rows.Err(); err != nil {
		return snowflakeSays(err)
	}
	var idle sql.NullFloat64
	if err := db.QueryRowContext(ctx, snowflakeIdle, -days).Scan(&idle); err != nil {
		return snowflakeSays(err)
	}
	if idle.Valid {
		h.Idle = &idle.Float64
	}
	return nil
}

func snowflakeSays(err error) error {
	var e *sf.SnowflakeError
	if errors.As(err, &e) {
		return fmt.Errorf("Snowflake refused with code %d. Does the login have the database roles SNOWFLAKE.GOVERNANCE_VIEWER and SNOWFLAKE.USAGE_VIEWER?", e.Number)
	}
	return errors.New("Snowflake cannot be reached")
}

// BigQuery reads the jobs of a project. The login needs roles/bigquery.resourceViewer and
// roles/bigquery.jobUser. The question itself is billed like any query, at least 10 MB.
type BigQuery struct {
	Project, Region string
	Key             []byte                // empty: the person's own sign-in
	options         []option.ClientOption // for tests
}

var region = regexp.MustCompile(`^[a-z][a-z0-9-]+$`)

func (b BigQuery) Scan(ctx context.Context, days int, price float64) (*Report, error) {
	place := strings.ToLower(b.Region)
	if !region.MatchString(place) {
		return nil, errors.New("the region looks like eu, us or europe-west3")
	}
	opts := b.options
	if len(b.Key) > 0 {
		opts = append(opts, option.WithAuthCredentialsJSON(option.ServiceAccount, b.Key))
	}
	client, err := bq.NewClient(ctx, b.Project, opts...)
	if err != nil {
		return nil, errors.New("BigQuery cannot be opened. Sign in with gcloud auth application-default login, or give a key file")
	}
	defer client.Close()
	client.Location = place
	q := client.Query(`SELECT start_time, LOWER(user_email) AS who, LEFT(query, 20000) AS text, TIMESTAMP_DIFF(end_time, start_time, MILLISECOND) / 1000 AS seconds,
  IFNULL(total_bytes_processed, 0) AS bytes, IF(reservation_id IS NULL, total_bytes_billed, NULL) AS billed, error_result IS NOT NULL AS failed
FROM ` + "`region-" + place + "`" + `.INFORMATION_SCHEMA.JOBS_BY_PROJECT
WHERE creation_time >= TIMESTAMP_SUB(CURRENT_TIMESTAMP(), INTERVAL @days DAY) AND state = 'DONE' AND job_type = 'QUERY' AND IFNULL(statement_type, '') != 'SCRIPT'
ORDER BY start_time LIMIT 500000`)
	q.Parameters = []bq.QueryParameter{{Name: "days", Value: days}}
	it, err := q.Read(ctx)
	if err != nil {
		return nil, googleSays(err)
	}
	h := &History{Engine: "bigquery", Unit: "TB billed", Price: price}
	for {
		var row struct {
			Start_time time.Time
			Who, Text  bq.NullString
			Seconds    float64
			Bytes      int64
			Billed     bq.NullInt64
			Failed     bool
		}
		err := it.Next(&row)
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, googleSays(err)
		}
		one := Query{At: row.Start_time, User: row.Who.StringVal, SQL: row.Text.StringVal, Seconds: row.Seconds, Bytes: row.Bytes, Failed: row.Failed}
		if row.Billed.Valid {
			tb := float64(row.Billed.Int64) / (1 << 40)
			one.Units = &tb
		}
		h.Add(one)
	}
	return h.Report("BigQuery project " + b.Project + ", region " + place), nil
}

func googleSays(err error) error {
	var e *googleapi.Error
	if errors.As(err, &e) {
		return fmt.Errorf("BigQuery refused with status %d. Does the login have the roles BigQuery Resource Viewer and BigQuery Job User in this project?", e.Code)
	}
	return errors.New("BigQuery cannot be reached, or nobody is signed in")
}
