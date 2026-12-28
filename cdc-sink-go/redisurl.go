// The Redis address that all services share, with TLS (the same as platform-go/internal/redisurl). The names are those of redis-py:
//
//	rediss://:password@host:6379/0?ssl_ca_certs=/tls/ca.crt&ssl_certfile=/tls/tls.crt&ssl_keyfile=/tls/tls.key
//
// The certificate must name the host. Without ssl_ca_certs the authorities of the system are trusted.
package main

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"os"

	"github.com/redis/go-redis/v9"
)

// redisOptions never puts the address into an error: it has the password in it.
func redisOptions(address string) (*redis.Options, error) {
	u, err := url.Parse(address)
	if err != nil {
		return nil, errors.New("REDIS_URL is not a Redis address")
	}
	q := u.Query()
	take := func(name string) string { v := q.Get(name); q.Del(name); return v }
	ca, cert, key := take("ssl_ca_certs"), take("ssl_certfile"), take("ssl_keyfile")
	take("ssl_check_hostname") // always done here
	if v := take("ssl_cert_reqs"); v != "" && v != "required" || u.Fragment == "insecure" {
		return nil, errors.New("REDIS_URL asks to accept any certificate, which this service does not do. Name the authority with ssl_ca_certs")
	}
	u.RawQuery = q.Encode()
	opt, err := redis.ParseURL(u.String())
	if err != nil {
		return nil, errors.New("REDIS_URL is not a Redis address, or has a setting that is not known")
	}
	if ca == "" && cert == "" && key == "" {
		return opt, nil
	}
	if opt.TLSConfig == nil {
		return nil, errors.New("REDIS_URL names certificates but does not start with rediss://, so nothing would be encrypted")
	}
	if ca != "" {
		pem, err := os.ReadFile(ca)
		if err != nil {
			return nil, fmt.Errorf("ssl_ca_certs of REDIS_URL: %w", err)
		}
		opt.TLSConfig.RootCAs = x509.NewCertPool()
		if !opt.TLSConfig.RootCAs.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("ssl_ca_certs of REDIS_URL: %s holds no certificate", ca)
		}
	}
	if (cert == "") != (key == "") {
		return nil, errors.New("REDIS_URL needs both ssl_certfile and ssl_keyfile for a client certificate")
	}
	if cert != "" {
		pair, err := tls.LoadX509KeyPair(cert, key)
		if err != nil {
			return nil, fmt.Errorf("the client certificate of REDIS_URL cannot be used: %w", err)
		}
		opt.TLSConfig.Certificates = []tls.Certificate{pair}
	}
	return opt, nil
}
