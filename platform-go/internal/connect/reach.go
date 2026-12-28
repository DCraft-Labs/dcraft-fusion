package connect

import (
	"cmp"
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"dcraft/platform/internal/netguard"
)

// Sources and destinations are where a customer says. That may be a private network, because databases on the
// premises are in one, but not this installation or the machine it runs on: see netguard, which also has the
// settings of the operator. Every client here connects with Dial or HTTP.

const stagger = 300 * time.Millisecond

// Reachable refuses a forbidden address before any driver sees it, so that the error is the same everywhere.
// Dial checks again. A name that cannot be found now is left to the driver, because it may be there later.
func Reachable(ctx context.Context, host string, port int) error {
	if _, err := netguard.Resolve(ctx, host, strconv.Itoa(port)); errors.Is(err, netguard.ErrInternal) {
		return Fatal(err)
	}
	return nil
}

// Dial looks the name up once and connects to the address that was checked. With several addresses the next one
// is tried a moment later, and the first that answers is used: one of them can be a server that is down.
func Dial(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil || !strings.HasPrefix(network, "tcp") && network != "udp" {
		return nil, Fatal(netguard.ErrInternal) // such as a socket file
	}
	ips, err := netguard.Resolve(ctx, host, port)
	if errors.Is(err, netguard.ErrInternal) {
		return nil, Fatal(err)
	}
	if err != nil {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	ctx, cancel := context.WithCancel(ctx) // ends the other tries, not the connection that is returned
	defer cancel()
	type result struct {
		conn net.Conn
		err  error
	}
	results := make(chan result, len(ips))
	for i, ip := range ips {
		go func() {
			select {
			case <-ctx.Done():
				results <- result{nil, ctx.Err()}
				return
			case <-time.After(time.Duration(i) * stagger):
			}
			d := net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
			conn, err := d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			results <- result{conn, err}
		}()
	}
	var failed error
	for i := range ips {
		r := <-results
		if r.err == nil {
			go func() {
				for range len(ips) - 1 - i {
					if late := <-results; late.conn != nil {
						late.conn.Close()
					}
				}
			}()
			return r.conn, nil
		}
		failed = cmp.Or(failed, r.err)
	}
	return nil, failed
}

// HTTP is a client for an address that a customer typed. It follows no redirect: that could take the login to
// a place nobody agreed to.
func HTTP(timeout time.Duration) (*http.Client, *http.Transport) {
	t := netguard.Transport()
	t.MaxIdleConnsPerHost = 10 // files are read in parallel
	return &http.Client{Transport: internalIsFatal{t}, Timeout: timeout, CheckRedirect: netguard.NoRedirects}, t
}

// internalIsFatal marks a forbidden address, because the libraries of the clouds try everything else again.
type internalIsFatal struct{ *http.Transport }

func (t internalIsFatal) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := t.Transport.RoundTrip(r)
	if errors.Is(err, netguard.ErrInternal) {
		err = Fatal(err)
	}
	return res, err
}

// Dialer is Dial for drivers that want a type.
type Dialer struct{ Host string }

func (Dialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return Dial(ctx, network, address)
}

// HostName tells go-mssqldb to leave the lookup of names to DialContext.
func (d Dialer) HostName() string { return d.Host }
