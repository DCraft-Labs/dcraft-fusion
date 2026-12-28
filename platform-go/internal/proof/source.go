package proof

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/erase"
	"dcraft/platform/internal/worker"
)

const (
	statementTime = 30 * time.Second
	connectTime   = 15 * time.Second
	appName       = "dcraft-proof"
)

// address is where a source is and how to log in. Never print it.
type address struct {
	Engine    string         `json:"engine"`
	Host      string         `json:"host"`
	Port      int            `json:"port"`
	Database  string         `json:"database"`
	Username  string         `json:"username"`
	Password  string         `json:"password"`
	SSL       bool           `json:"ssl_enabled"`
	SSLConfig map[string]any `json:"ssl_config"`
	SSHTunnel bool           `json:"ssh_tunnel"`
	Config    map[string]any `json:"config"`

	Kind     string           `json:"kind"` // of the engine "connect"
	Settings connect.Settings `json:"settings"`
}

// source reads one table, read-only, a small page at a time.
type source interface {
	// page returns up to limit rows with after < key <= to in key order. Nil means open.
	page(ctx context.Context, after, to *string, limit int) ([]record, error)
	// byKeys reads single rows.
	byKeys(ctx context.Context, keys []string) (map[string]record, error)
	// mark is what the source has now.
	mark(ctx context.Context) (connect.Mark, error)
	// ranged says whether page accepts after and to.
	ranged() bool
	close()
}

// errSlow means a statement ran into its time limit. A smaller page may work.
var errSlow = errors.New("the source took too long to answer")

func openSource(ctx context.Context, t *task, fields fieldList, who *people) (source, *plan, error) {
	if t.Source.SSHTunnel {
		return nil, nil, worker.Permanent(errors.New("sources behind an SSH tunnel cannot be compared yet"))
	}
	switch t.Source.Engine {
	case "mysql", "postgres":
		return openSQL(ctx, t, fields, who)
	case "mongodb":
		return openMongo(ctx, t, fields, who)
	case "connect":
		return openConnect(ctx, t, fields, who)
	}
	return nil, nil, worker.Permanent(fmt.Errorf("sources of type %q cannot be compared", t.Source.Engine))
}

// people recognises the rows of erased people, which must stay out of the lake.
type people struct {
	field string // empty when nobody was erased from this table
	key   []byte
	gone  map[string]bool
}

func newPeople(t *task) (*people, error) {
	p := &people{gone: map[string]bool{}}
	if len(t.Suppressed) == 0 {
		return p, nil
	}
	key, err := erase.HashKey()
	if err != nil {
		return nil, worker.Permanent(err)
	}
	if t.PersonField == "" {
		return nil, worker.Permanent(errors.New("people were erased from this table, but its person column is not known"))
	}
	p.field, p.key = t.PersonField, key
	for _, h := range t.Suppressed {
		p.gone[h] = true
	}
	return p, nil
}

func (p *people) erased(value string, number bool) bool {
	if number {
		value = erase.NumberText(value)
	}
	return p.gone[erase.Hash(p.key, value)]
}

func setting(m map[string]any, names ...string) string {
	for _, n := range names {
		if s, ok := m[n].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

// tlsConfig follows the modes the rest of the product uses. Nil means no TLS.
func (a *address) tlsConfig() (*tls.Config, error) {
	mode := setting(a.SSLConfig, "ssl_mode")
	if !a.SSL || mode == "disable" {
		return nil, nil
	}
	c := &tls.Config{ServerName: a.Host, MinVersion: tls.VersionTLS12}
	if ca := setting(a.SSLConfig, "ssl_ca"); ca != "" {
		c.RootCAs = x509.NewCertPool()
		if !c.RootCAs.AppendCertsFromPEM([]byte(ca)) {
			return nil, worker.Permanent(errors.New("the source's CA certificate cannot be read"))
		}
	}
	cert, key := setting(a.SSLConfig, "ssl_cert"), setting(a.SSLConfig, "ssl_key")
	if cert != "" && key != "" {
		pair, err := tls.X509KeyPair([]byte(cert), []byte(key))
		if err != nil {
			return nil, worker.Permanent(errors.New("the source's client certificate or key cannot be read"))
		}
		c.Certificates = []tls.Certificate{pair}
	}
	switch mode {
	case "verify-full":
	case "verify-ca": // the chain is checked, the host name is not
		c.InsecureSkipVerify = true
		c.VerifyConnection = func(s tls.ConnectionState) error {
			if len(s.PeerCertificates) == 0 {
				return errors.New("the source sent no certificate")
			}
			opts := x509.VerifyOptions{Roots: c.RootCAs, Intermediates: x509.NewCertPool()}
			for _, extra := range s.PeerCertificates[1:] {
				opts.Intermediates.AddCert(extra)
			}
			_, err := s.PeerCertificates[0].Verify(opts)
			return err
		}
	default: // require: encrypted, but the server is not checked
		c.InsecureSkipVerify = true
	}
	return c, nil
}

// clean keeps the password out of an error message.
func (a *address) clean(err error) error {
	if err == nil || a.Password == "" || !strings.Contains(err.Error(), a.Password) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), a.Password, "***"))
}
