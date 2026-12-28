package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writePair(t *testing.T, dir string, serial int64, at time.Time) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c := &x509.Certificate{SerialNumber: big.NewInt(serial), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		DNSNames: []string{"policyd"}}
	der, err := x509.CreateCertificate(rand.Reader, c, c, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := x509.MarshalECPrivateKey(key)
	for name, block := range map[string]*pem.Block{"crt": {Type: "CERTIFICATE", Bytes: der}, "key": {Type: "EC PRIVATE KEY", Bytes: raw}} {
		file := filepath.Join(dir, name)
		if err := os.WriteFile(file, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(file, at, at); err != nil {
			t.Fatal(err)
		}
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer lis.Close()
	return lis.Addr().String()
}

func TestTLSAndRenewedCertificates(t *testing.T) {
	dir, addr, now := t.TempDir(), freeAddr(t), time.Now()
	writePair(t, dir, 1, now.Add(-time.Minute))
	t.Setenv("POLICYD_TLS_CERT", filepath.Join(dir, "crt"))
	t.Setenv("POLICYD_TLS_KEY", filepath.Join(dir, "key"))
	t.Setenv("POLICYD_TLS_ADDR", addr)
	ctx, stop := context.WithCancel(context.Background())
	failed := make(chan error, 1)
	wait, err := serveTLS(ctx, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }), failed)
	if err != nil {
		t.Fatal(err)
	}
	serial := func() int64 {
		t.Helper()
		// Only the serial number is of interest here.
		client := http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, DisableKeepAlives: true}}
		res, err := client.Get("https://" + addr)
		if err != nil || res.StatusCode != 204 {
			t.Fatal(res, err)
		}
		res.Body.Close()
		return res.TLS.PeerCertificates[0].SerialNumber.Int64()
	}
	if got := serial(); got != 1 {
		t.Fatal("first certificate", got)
	}
	writePair(t, dir, 2, now)
	if got := serial(); got != 2 {
		t.Error("the renewed certificate is not used", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "key"), []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := serial(); got != 2 {
		t.Error("a broken file must not take the service away", got)
	}
	stop()
	wait()
	if _, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		t.Error("still listening")
	}
	select {
	case err := <-failed:
		t.Error(err)
	default:
	}
}

func TestTLSSettingsThatCannotWork(t *testing.T) {
	dir := t.TempDir()
	if wait, err := serveTLS(context.Background(), nil, nil); err != nil {
		t.Error("not set means off", err)
	} else {
		wait()
	}
	t.Setenv("POLICYD_TLS_CERT", filepath.Join(dir, "crt"))
	if _, err := serveTLS(context.Background(), nil, nil); err == nil {
		t.Error("a certificate without a key was accepted")
	}
}
