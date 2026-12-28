package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"dcraft/platform/internal/scan"
)

const scanUsage = `dcraft scan looks at a system and writes one HTML page. It only reads, needs no installation,
and sends nothing anywhere.

  dcraft scan iceberg --type rest --uri https://catalog.example.com --warehouse main
  dcraft scan postgres postgresql://reader@db.example.com/shop
  dcraft scan personal postgresql://reader@db.example.com/shop
  dcraft scan personal --type glue --region eu-west-1
  dcraft scan warehouse --snowflake myorg-myaccount --user READER --key-file key.pem --warehouse SMALL
  dcraft scan warehouse --bigquery my-project --region eu
  dcraft scan warehouse --file history.csv     (columns time, query, and user, seconds, bytes, units, failed)

Common:   --out FILE     the page (default: dcraft-scan-….html)
          --fail         end with an error when a problem was found

Logins never belong on the command line, where others on this computer can read them:
  PostgreSQL      PGPASSWORD or the file .pgpass
  Catalog         DCRAFT_SCAN_CREDENTIAL (id:secret) or DCRAFT_SCAN_TOKEN; DCRAFT_SCAN_URI for an address with a password
  Storage         your usual sign-in of AWS, Google or Azure
  BigQuery        your usual sign-in of Google, or --key-file
`

func (a *app) scan(ctx context.Context, args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") || args[0] == "help" {
		fmt.Fprint(a.out, scanUsage)
		return nil
	}
	what := args[0]
	f := flag.NewFlagSet("scan "+what, flag.ContinueOnError)
	f.Usage = func() { fmt.Fprint(a.err, scanUsage, "\nFlags of dcraft scan ", what, ":\n"); f.PrintDefaults() }
	out := f.String("out", "dcraft-scan-"+what+".html", "where to write the page")
	fail := f.Bool("fail", false, "end with an error when a problem was found")
	say := func(name string) { fmt.Fprintln(a.err, "  looking at", name) }
	var work func(words []string) (*scan.Report, error)
	switch what {
	case "iceberg":
		o := a.catalogFlags(f)
		work = func(words []string) (*scan.Report, error) {
			if err := a.catalogReady(o, words); err != nil {
				return nil, err
			}
			return o.Scan(ctx, say)
		}
	case "postgres":
		work = func(words []string) (*scan.Report, error) {
			address, err := noPassword(words)
			if err != nil {
				return nil, err
			}
			return scan.PostgresLog(ctx, address)
		}
	case "personal":
		o := a.catalogFlags(f)
		work = func(words []string) (*scan.Report, error) {
			if o.Type != "" {
				if err := a.catalogReady(o, words); err != nil {
					return nil, err
				}
				return o.PersonalIceberg(ctx, say)
			}
			address, err := noPassword(words)
			if err != nil {
				return nil, err
			}
			return scan.PersonalPostgres(ctx, address, o.Tables, o.Most, say)
		}
	case "warehouse":
		work = a.warehouse(ctx, f)
	default:
		return misused("dcraft scan knows iceberg, postgres, personal and warehouse")
	}
	words, err := a.parse(f, args[1:], 0, 1)
	if err != nil {
		return err
	}
	r, err := work(words)
	if err != nil {
		return err
	}
	return a.page(r, *out, *fail)
}

func (a *app) page(r *scan.Report, out string, fail bool) error {
	var b bytes.Buffer
	if err := r.HTML(&b); err != nil {
		return err
	}
	if err := os.WriteFile(out, b.Bytes(), 0o600); err != nil { // names of tables and columns are not for everybody
		return err
	}
	for _, one := range r.Findings {
		fmt.Fprintf(a.out, "%-12s %s\n", one.Level, one.What)
	}
	whole, err := filepath.Abs(out)
	if err != nil {
		whole = out
	}
	fmt.Fprintln(a.out, "The page is in", whole)
	if n := r.Problems(); fail && n > 0 {
		return fmt.Errorf("%d problems", n)
	}
	return nil
}

func noPassword(words []string) (string, error) {
	if len(words) == 0 {
		return "", nil
	}
	if u, err := url.Parse(words[0]); err == nil {
		if _, has := u.User.Password(); has || u.Query().Has("password") {
			return "", errors.New("the address holds a password, which others on this computer can read. Take it out, and set PGPASSWORD")
		}
	}
	if strings.Contains(words[0], "password=") {
		return "", errors.New("take the password out of the address, and set PGPASSWORD")
	}
	return words[0], nil
}

func (a *app) catalogFlags(f *flag.FlagSet) *scan.Iceberg {
	o := &scan.Iceberg{Credential: a.value("DCRAFT_SCAN_CREDENTIAL"), Token: a.value("DCRAFT_SCAN_TOKEN")}
	f.StringVar(&o.Type, "type", "", "catalog: rest, nessie, polaris, unity, s3tables, biglake, glue or sql")
	f.StringVar(&o.Name, "name", "", "name of an SQL catalog, as its writers call it")
	f.StringVar(&o.URI, "uri", "", "address of the catalog")
	f.StringVar(&o.Warehouse, "warehouse", "", "name or place of the warehouse")
	f.StringVar(&o.Region, "region", "", "region, for AWS")
	f.StringVar(&o.S3Endpoint, "s3-endpoint", "", "address of a storage that speaks S3 and is not AWS")
	f.StringVar(&o.Scope, "scope", "", "scope of the sign-in")
	f.StringVar(&o.AuthURI, "auth-uri", "", "address that gives out tokens")
	f.StringVar(&o.Tables, "tables", "", "only these tables, like sales.*")
	f.IntVar(&o.Most, "most", 200, "how many tables to look at")
	return o
}

func (a *app) catalogReady(o *scan.Iceberg, words []string) error {
	if len(words) > 0 {
		return misused("a catalog is given with --type and --uri")
	}
	if u, err := url.Parse(o.URI); err == nil && u.User != nil {
		return errors.New("the address holds a login, which others on this computer can read. Set it as DCRAFT_SCAN_URI instead")
	}
	o.URI = cmp.Or(a.value("DCRAFT_SCAN_URI"), o.URI)
	switch {
	case o.Type == "":
		return misused("say which catalog with --type")
	case o.URI == "" && o.Type != "glue":
		return misused("give the address of the catalog with --uri")
	case o.Type == "sql" && o.Name == "":
		return misused("an SQL catalog needs --name, as its writers call it")
	case o.Most < 1:
		return misused("--most must be at least 1")
	}
	return nil
}

func (a *app) warehouse(ctx context.Context, f *flag.FlagSet) func([]string) (*scan.Report, error) {
	account := f.String("snowflake", "", "name of the Snowflake account, like myorg-myaccount")
	user := f.String("user", "", "Snowflake user")
	role := f.String("role", "", "Snowflake role")
	compute := f.String("warehouse", "", "Snowflake warehouse that answers the question")
	project := f.String("bigquery", "", "Google project")
	region := f.String("region", "us", "BigQuery region")
	key := f.String("key-file", "", "private key of the Snowflake user, or key file of a Google service account")
	file := f.String("file", "", "history as CSV")
	engine := f.String("engine", "trino", "whose SQL the file holds: snowflake, bigquery, databricks, trino, postgres")
	unit := f.String("unit", "units", "what the column units of the file counts")
	days := f.Int("days", 14, "how far to look back")
	price := f.Float64("price", 0, "USD for one credit or one TB, from your contract")
	return func(words []string) (*scan.Report, error) {
		if len(words) > 0 {
			return nil, misused("give the warehouse with --snowflake, --bigquery or --file")
		}
		if *days < 1 || *days > 180 || *price < 0 {
			return nil, misused("--days must be 1 to 180, and --price not below 0")
		}
		var secret []byte
		if *key != "" {
			raw, err := os.ReadFile(*key)
			if err != nil {
				return nil, err
			}
			secret = raw
		}
		switch {
		case *account != "":
			if *user == "" || len(secret) == 0 {
				return nil, misused("Snowflake needs --user and --key-file")
			}
			return scan.Snowflake{Account: *account, User: *user, Role: *role, Warehouse: *compute, Key: string(secret)}.Scan(ctx, *days, *price)
		case *project != "":
			return scan.BigQuery{Project: *project, Region: *region, Key: secret}.Scan(ctx, *days, *price)
		case *file != "":
			in, err := os.Open(*file)
			if err != nil {
				return nil, err
			}
			defer in.Close()
			h := &scan.History{Engine: *engine, Unit: *unit, Price: *price}
			if err := h.HistoryFile(in); err != nil {
				return nil, err
			}
			return h.Report("File " + filepath.Base(*file)), nil
		}
		return nil, misused("give the warehouse with --snowflake, --bigquery or --file")
	}
}
