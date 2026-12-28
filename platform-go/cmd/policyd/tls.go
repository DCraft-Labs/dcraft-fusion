package main

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"time"
)

// keyPair is a certificate that may be renewed while policyd runs. The files are looked at
// when somebody connects, and read again when they have changed.
type keyPair struct {
	cert, key string
	mu        sync.Mutex
	read      [2]time.Time // of the files that current came from
	current   *tls.Certificate
}

// tlsFrom reads the files named by the two settings. Nil when neither is set.
func tlsFrom(certEnv, keyEnv string) (*tls.Config, error) {
	p := &keyPair{cert: os.Getenv(certEnv), key: os.Getenv(keyEnv)}
	if p.cert == "" && p.key == "" {
		return nil, nil
	}
	if _, err := p.get(nil); err != nil {
		return nil, fmt.Errorf("%s and %s: %w", certEnv, keyEnv, err)
	}
	return &tls.Config{GetCertificate: p.get, MinVersion: tls.VersionTLS12}, nil
}

func (p *keyPair) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var now [2]time.Time
	for i, name := range []string{p.cert, p.key} {
		if info, err := os.Stat(name); err == nil {
			now[i] = info.ModTime()
		}
	}
	if p.current != nil && now == p.read {
		return p.current, nil
	}
	pair, err := tls.LoadX509KeyPair(p.cert, p.key)
	if err != nil {
		if p.current == nil {
			return nil, err
		}
		// Perhaps only one of the two files is new so far. The next caller tries again.
		slog.Error("could not read the new certificate, the old one stays in use", "err", err)
		return p.current, nil
	}
	p.current, p.read = &pair, now
	return p.current, nil
}

// serveTLS answers the same routes as LISTEN_ADDR, encrypted, when a certificate is set.
func serveTLS(ctx context.Context, h http.Handler, failed chan<- error) (wait func(), err error) {
	config, err := tlsFrom("POLICYD_TLS_CERT", "POLICYD_TLS_KEY")
	if err != nil || config == nil {
		return func() {}, err
	}
	lis, err := net.Listen("tcp", cmp.Or(os.Getenv("POLICYD_TLS_ADDR"), ":8443"))
	if err != nil {
		return nil, err
	}
	srv := &http.Server{Handler: h, TLSConfig: config, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		IdleTimeout: 2 * time.Minute} // longer than the gateways keep one, or they send into a closing connection
	go func() {
		if err := srv.ServeTLS(lis, "", ""); !errors.Is(err, http.ErrServerClosed) {
			failed <- err
		}
	}()
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-ctx.Done()
		last, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		_ = srv.Shutdown(last)
	}()
	slog.Info("policyd listening with TLS", "addr", lis.Addr().String())
	return func() { <-done }, nil
}
