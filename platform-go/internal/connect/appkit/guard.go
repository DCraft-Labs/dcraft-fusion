// Package appkit is what the sources for business applications share: calls over HTTP that
// cannot reach our own network, tokens, the tables that say who may see what, and sending.
package appkit

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"
)

// ErrInternal means that an address leads into a private network.
var ErrInternal = errors.New("the address points inside a private network, which is not allowed")

// Ranges that IsGlobalUnicast and IsPrivate let through but that are not the public internet,
// or that carry an IPv4 address which may be a private one.
var reserved = prefixes("0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15",
	"198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "168.63.129.16/32", // the last one answers inside Azure
	"2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20")

var publicV6 = netip.MustParsePrefix("2000::/3")

func prefixes(in ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(in))
	for i, p := range in {
		out[i] = netip.MustParsePrefix(p)
	}
	return out
}

// Public says whether an address is on the public internet.
func Public(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsGlobalUnicast() || a.IsPrivate() || a.Zone() != "" || a.Is6() && !publicV6.Contains(a) {
		return false
	}
	for _, p := range reserved {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// allowedHosts are internal names that the operator of this service opened, never a customer.
func allowedHosts() map[string]bool {
	out := map[string]bool{}
	for _, h := range strings.Split(os.Getenv("CONNECT_ALLOWED_INTERNAL_HOSTS"), ",") {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			out[h] = true
		}
	}
	return out
}

// CheckURL accepts an address that a person entered: https, without a login in it.
func CheckURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" {
		return nil, errors.New("this is not a valid web address")
	}
	if u.User != nil {
		return nil, errors.New("the address must not contain a user name or password")
	}
	open := allowedHosts()[strings.ToLower(u.Hostname())]
	if u.Scheme != "https" && !(u.Scheme == "http" && open) {
		return nil, errors.New("the address must start with https://")
	}
	if a, err := netip.ParseAddr(u.Hostname()); err == nil && !open && !Public(a) {
		return nil, ErrInternal
	}
	return u, nil
}

// transport checks the IP address of every connection at the moment it is made. A name that
// points elsewhere later, and a redirect, therefore meet the same check.
func transport() *http.Transport {
	open := allowedHosts()
	plain := &net.Dialer{Timeout: 15 * time.Second}
	guarded := &net.Dialer{Timeout: 15 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		at, err := netip.ParseAddrPort(address)
		if err != nil || !Public(at.Addr()) {
			return ErrInternal
		}
		return nil
	}}
	return &http.Transport{
		Proxy: nil, // a proxy would connect for us, without the check
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if host, _, err := net.SplitHostPort(addr); err == nil && open[strings.ToLower(host)] {
				return plain.DialContext(ctx, network, addr)
			}
			return guarded.DialContext(ctx, network, addr)
		},
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 3 * time.Minute,
		IdleConnTimeout:       time.Minute,
		MaxIdleConnsPerHost:   16,
	}
}
