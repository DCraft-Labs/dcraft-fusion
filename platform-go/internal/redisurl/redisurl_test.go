package redisurl

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// authority writes ca.crt, and a certificate with its key for 127.0.0.1, into a folder.
func authority(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	write := func(name, kind string, der []byte) {
		if err := os.WriteFile(filepath.Join(dir, name), pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test"}, NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	write("ca.crt", "CERTIFICATE", der)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}}
	der, _ = x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, key)
	write("tls.crt", "CERTIFICATE", der)
	private, _ := x509.MarshalPKCS8PrivateKey(key)
	write("tls.key", "PRIVATE KEY", private)
	return dir
}

func TestCertificates(t *testing.T) {
	ours, theirs := authority(t), authority(t)
	pair, err := tls.LoadX509KeyPair(ours+"/tls.crt", ours+"/tls.key")
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	text, _ := os.ReadFile(ours + "/ca.crt")
	pool.AppendCertsFromPEM(text)
	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{pair}, ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { c.Write([]byte("x")); c.Close() }()
		}
	}()
	reach := func(ca, client string) error {
		opt, err := Options("rediss://:pw@" + l.Addr().String() + "/3?ssl_ca_certs=" + ca + "/ca.crt&ssl_certfile=" + client + "/tls.crt&ssl_keyfile=" + client + "/tls.key&ssl_check_hostname=true")
		if err != nil {
			t.Fatal(err)
		}
		if opt.DB != 3 || opt.Password != "pw" {
			t.Fatalf("%d %q", opt.DB, opt.Password)
		}
		c, err := tls.Dial("tcp", opt.Addr, opt.TLSConfig)
		if err != nil {
			return err
		}
		defer c.Close()
		_, err = c.Read(make([]byte, 1))
		return err
	}
	if err := reach(ours, ours); err != nil {
		t.Fatal(err)
	}
	if err := reach(theirs, ours); err == nil {
		t.Fatal("a server of another authority was accepted")
	}
	if err := reach(ours, theirs); err == nil {
		t.Fatal("the server accepted a client of another authority: the client certificate is not sent")
	}
}

func TestRefused(t *testing.T) {
	for address, why := range map[string]string{
		"redis://:geheim@h:1/0?ssl_ca_certs=/x":             "rediss",
		"rediss://:geheim@h:1/0?ssl_cert_reqs=none":         "any certificate",
		"rediss://:geheim@h:1/0?ssl_ca_certs=/no/such/file": "/no/such/file",
		"rediss://:geheim@h:1/0?ssl_certfile=/x":            "both",
		"rediss://:geheim@h:1/0?what=1":                     "not known",
		"http://:geheim@h":                                  "not a Redis address",
	} {
		if _, err := Options(address); err == nil || !strings.Contains(err.Error(), why) || strings.Contains(err.Error(), "geheim") {
			t.Errorf("%v, want %q", err, why)
		}
	}
}

// REDIS_TLS_TEST_URL is the address of a real server, as the integration test starts one.
func TestRealServer(t *testing.T) {
	address := os.Getenv("REDIS_TLS_TEST_URL")
	if address == "" {
		t.Skip("REDIS_TLS_TEST_URL is not set")
	}
	opt, err := Options(address)
	if err != nil {
		t.Fatal(err)
	}
	c := redis.NewClient(opt)
	defer c.Close()
	if err := c.Ping(context.Background()).Err(); err != nil {
		t.Fatal(err)
	}
}
