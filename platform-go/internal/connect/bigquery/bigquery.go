// Package bigquery writes to BigQuery with the Storage Write API and its change data capture.
//
// Tables have a primary key, and every row is sent as UPSERT or DELETE with a sequence number.
// BigQuery keeps the row with the highest number for each key, so a batch that arrives twice changes
// nothing and an older batch that arrives late is ignored. A plain SELECT is always right: BigQuery
// merges the newest rows into the result, which costs a little more than reading a table at rest.
//
// The numbers are the order of the batches, on BigQuery's own clock. They cannot be read back, so
// the clock of this computer, which can be set back, is not used.
package bigquery

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	bq "cloud.google.com/go/bigquery"
	"cloud.google.com/go/bigquery/storage/managedwriter"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/warehouse"
)

func init() { connect.RegisterDestination("bigquery", open) }

type destination struct {
	project, location string
	travel            time.Duration
	rest              *bq.Client
	write             *managedwriter.Client
	stop              context.CancelFunc
	life              context.Context // of the streams
	versions          warehouse.Versions
	timed             bool
	streams           map[string]*stream
	noting            map[string]bool // tables with the keys of a reload that are there, see reload.go
	pause             time.Duration   // between looks for new columns
}

var projectName = regexp.MustCompile(`^[a-z][a-z0-9.:-]*[a-z0-9]$`)

func open(_ context.Context, s connect.Settings) (connect.Destination, error) {
	if err := s.Need("project"); err != nil {
		return nil, err
	}
	var opts []option.ClientOption
	switch how := s.Str("sign_in"); how {
	case "", "service account key", "workload identity":
		field, kind := "service_account_key", option.ServiceAccount
		if how == "workload identity" {
			field, kind = "workload_identity", option.ExternalAccount
		}
		if err := s.Need(field); err != nil {
			return nil, err
		}
		if err := warehouse.GoogleKey([]byte(s.Str(field)), string(kind)); err != nil {
			return nil, connect.Fatal(err)
		}
		opts = append(opts, option.WithAuthCredentialsJSON(kind, []byte(s.Str(field))))
	case "account of this service":
	default:
		return nil, connect.Fatal(errors.New("the way to sign in is not known"))
	}
	return start(s, opts, opts)
}

// start opens the clients. They sign in at the first call.
func start(s connect.Settings, rest, write []option.ClientOption) (*destination, error) {
	d := &destination{project: s.Str("project"), location: s.Str("location"), travel: time.Duration(s.Int("time_travel_days", 7)) * 24 * time.Hour,
		streams: map[string]*stream{}, noting: map[string]bool{}, pause: 5 * time.Second}
	if d.location == "" {
		d.location = "US"
	}
	if !projectName.MatchString(d.project) {
		return nil, connect.Fatal(errors.New("the project ID is not valid"))
	}
	if d.travel < 48*time.Hour || d.travel > 7*24*time.Hour {
		return nil, connect.Fatal(errors.New("the days of time travel must be 2 to 7"))
	}
	d.life, d.stop = context.WithCancel(context.Background())
	var err error
	if d.rest, err = bq.NewClient(d.life, d.project, rest...); err == nil {
		d.rest.Location = d.location
		d.write, err = managedwriter.NewClient(d.life, d.project, write...)
	}
	if err != nil {
		_ = d.Close()
		return nil, connect.Fatal(errors.New("the BigQuery settings cannot be used"))
	}
	return d, nil
}

func (d *destination) Close() error {
	for name := range d.streams {
		d.forget(name)
	}
	if d.write != nil {
		_ = d.write.Close()
	}
	if d.rest != nil {
		_ = d.rest.Close()
	}
	d.stop()
	return nil
}

func (d *destination) Check(ctx context.Context) error {
	d.timed = false
	return d.clock(ctx)
}

// clock reads BigQuery's clock, once. It also shows whether the account may run queries.
func (d *destination) clock(ctx context.Context) error {
	if d.timed {
		return nil
	}
	it, err := d.rest.Query("SELECT UNIX_MICROS(CURRENT_TIMESTAMP())").Read(ctx)
	if err != nil {
		return explain(err)
	}
	var row []bq.Value
	if err := it.Next(&row); err != nil {
		return explain(err)
	}
	now, ok := row[0].(int64)
	if !ok {
		return errors.New("BigQuery did not tell the time")
	}
	d.versions.Clock(now)
	d.timed = true
	return nil
}

func missing(err error) bool {
	var e *googleapi.Error
	return errors.As(err, &e) && e.Code == http.StatusNotFound
}

// explain gives an error for people. It is only for calls without rows.
func explain(err error) error {
	if err == nil || errors.Is(err, iterator.Done) {
		return err
	}
	var e *googleapi.Error
	if errors.As(err, &e) {
		text := e.Message
		if r := []rune(text); len(r) > 400 {
			text = string(r[:400]) + " ..."
		}
		switch {
		case e.Code == http.StatusUnauthorized:
			return connect.Fatal(errors.New("BigQuery refuses the sign-in"))
		case e.Code == http.StatusForbidden && !strings.Contains(strings.ToLower(fmt.Sprint(e.Errors)), "ratelimit") && !strings.Contains(strings.ToLower(fmt.Sprint(e.Errors)), "quota"):
			return connect.Fatal(fmt.Errorf("the account has too few rights in BigQuery: %s", text))
		}
		return fmt.Errorf("BigQuery error %d: %s", e.Code, text)
	}
	var n net.Error
	if errors.As(err, &n) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("BigQuery cannot be reached: %w", err)
	}
	var job *bq.Error
	if errors.As(err, &job) {
		return fmt.Errorf("BigQuery refused a statement (%s): %s", job.Reason, job.Message)
	}
	return errors.New("Google refuses the sign-in, or BigQuery cannot be reached")
}
