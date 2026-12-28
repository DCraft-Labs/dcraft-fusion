// Package netguard keeps addresses that a customer typed, or that a customer's server names, away from this
// installation and from the machine it runs on: loopback, link-local and metadata addresses, and our own services.
// Other private networks are allowed, because lakes and databases on the premises are there.
//
// The name is looked up once and the connection goes to the address that was checked, so a name cannot point
// elsewhere in between. The operator opens a blocked address with ALLOWED_INTERNAL_HOSTS (host or host:port,
// separated by commas) and names more networks of this installation in INTERNAL_NETWORKS (10.1.0.0/16,...).
//
// The same file is in cdc-sink-go and platform-go, which are separate modules, and control-plane/app/utils/addresses.py
// follows the same rules. Change all three.
package netguard

import (
	"cmp"
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

// ErrInternal and ErrNotFound can be shown to customers.
var (
	ErrInternal = errors.New("the address belongs to this installation or to the machine it runs on, which is not allowed. The operator can allow it with ALLOWED_INTERNAL_HOSTS")
	ErrNotFound = errors.New("the name in the address could not be found")
	errForm     = errors.New("the address must look like https://host:port/path, without ? and #")
)

func prefixes(in ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(in))
	for i, p := range in {
		out[i] = netip.MustParsePrefix(p)
	}
	return out
}

var (
	// Never a server somebody runs: this host, metadata services outside the link-local range (Azure, Alibaba,
	// Oracle, AWS and Google over IPv6), reserved addresses, and IPv6 ranges that hide an IPv4 address.
	never = prefixes("0.0.0.0/8", "168.63.129.16/32", "100.100.100.200/32", "192.0.0.0/24", "240.0.0.0/4",
		"fd00:ec2::/32", "fd20:ce::254/128", "64:ff9b:1::/48", "2002::/16", "2001::/32")
	nat64 = netip.MustParsePrefix("64:ff9b::/96")
)

// The operator's own lake, which every customer may use.
var ownLake = []string{"CATALOG_URI", "S3_ENDPOINT"}

// CheckURL looks only at the form of an http(s) address and at an IP address in it. Dial does the rest.
func CheckURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || strings.ContainsAny(raw, "?#\\") {
		return nil, errForm
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil && !allowed(u.Hostname(), portOf(u)) && blocked(ip) {
		return nil, ErrInternal
	}
	return u, nil
}

func portOf(u *url.URL) string {
	return cmp.Or(u.Port(), map[string]string{"http": "80", "https": "443"}[u.Scheme])
}

// Resolve returns the addresses of a host that may be connected to. One bad address refuses them all.
func Resolve(ctx context.Context, host, port string) ([]netip.Addr, error) {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	open := allowed(host, port)
	name := host
	if ip, err := netip.ParseAddr(host); err == nil {
		if !open && blocked(ip) {
			return nil, ErrInternal
		}
		return []netip.Addr{ip}, nil
	}
	if !open && os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
		if !strings.Contains(host, ".") || strings.Contains(host+".", ".svc.") {
			return nil, ErrInternal
		}
		name = host + "." // whole names only: the cluster would find "redis.prod" by itself
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", name)
	if err != nil || len(ips) == 0 {
		return nil, ErrNotFound
	}
	if !open && slices.ContainsFunc(ips, blocked) {
		return nil, ErrInternal
	}
	return ips, nil
}

var dialer = net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}

// Dial is for http.Transport, database drivers and every other client that lets us make its connections.
func Dial(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil || !strings.HasPrefix(network, "tcp") {
		return nil, ErrInternal // such as a socket file
	}
	if isProxy(host, port) {
		return dialer.DialContext(ctx, network, address)
	}
	ips, err := Resolve(ctx, host, port)
	if err != nil {
		return nil, err
	}
	var failed error
	for _, ip := range ips {
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		failed = cmp.Or(failed, err)
	}
	return nil, failed
}

// Transport is Go's usual one with the check in it.
func Transport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	Guard(t)
	return t
}

// Guard puts the check into a transport. The operator's proxy (HTTPS_PROXY) stays in use; it connects for us, so
// the target is checked before.
func Guard(t *http.Transport) {
	t.DialContext, t.Proxy = Dial, func(r *http.Request) (*url.URL, error) {
		proxy, err := http.ProxyFromEnvironment(r)
		if proxy != nil && err == nil {
			_, err = Resolve(r.Context(), r.URL.Hostname(), portOf(r.URL))
		}
		return proxy, err
	}
}

// NoRedirects is for http.Client.CheckRedirect: the answer itself is returned.
func NoRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// Same says whether two http(s) addresses lead to the same server.
func Same(a, b string) bool {
	x, errX := url.Parse(a)
	y, errY := url.Parse(b)
	return errX == nil && errY == nil && x.Hostname() != "" && strings.EqualFold(x.Hostname(), y.Hostname()) && portOf(x) == portOf(y)
}

func allowed(host, port string) bool {
	entries := strings.Split(os.Getenv("ALLOWED_INTERNAL_HOSTS"), ",")
	for _, name := range ownLake {
		if u, err := url.Parse(os.Getenv(name)); err == nil && u.Hostname() != "" {
			entries = append(entries, net.JoinHostPort(u.Hostname(), portOf(u)))
		}
	}
	return slices.ContainsFunc(entries, func(e string) bool { return matches(strings.TrimSpace(e), host, port) })
}

// matches also takes the names below a host: a bucket can be part of the name of its storage.
func matches(entry, host, port string) bool {
	if h, p, err := net.SplitHostPort(entry); err == nil {
		if p != port {
			return false
		}
		entry = h
	}
	entry, host = strings.ToLower(entry), strings.ToLower(host)
	return entry != "" && (host == entry || strings.HasSuffix(host, "."+entry))
}

func isProxy(host, port string) bool {
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		if u, err := url.Parse(os.Getenv(name)); err == nil && u.Hostname() != "" && strings.EqualFold(u.Hostname(), host) && portOf(u) == port {
			return true
		}
	}
	return false
}

func blocked(ip netip.Addr) bool {
	ip = ip.Unmap().WithZone("")
	if nat64.Contains(ip) {
		b := ip.As16()
		ip = netip.AddrFrom4([4]byte(b[12:]))
	}
	if !ip.IsGlobalUnicast() { // loopback, link-local, multicast, unspecified
		return true
	}
	has := func(p netip.Prefix) bool { return p.Contains(ip) }
	return slices.ContainsFunc(never, has) || slices.ContainsFunc(ownNetworks(), has) ||
		(ip.IsPrivate() && slices.Contains(ownServices(), ip))
}

// ownNetworks are those that only this installation's containers are in, as far as we can see that from inside.
func ownNetworks() []netip.Prefix {
	var out []netip.Prefix
	for _, p := range strings.Split(os.Getenv("INTERNAL_NETWORKS"), ",") {
		if p, err := netip.ParsePrefix(strings.TrimSpace(p)); err == nil {
			out = append(out, p)
		}
	}
	api, err := netip.ParseAddr(os.Getenv("KUBERNETES_SERVICE_HOST"))
	if err == nil { // the first address of the range that services get theirs from
		bits := 16
		if api == netip.AddrFrom4([4]byte{10, 96, 0, 1}) { // kubeadm's range is larger
			bits = 12
		}
		if api.Is6() {
			bits = 108
		}
		if p, err := api.Prefix(bits); err == nil {
			out = append(out, p)
		}
	} else if !inContainer() {
		return out
	}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil {
			out = append(out, p.Masked())
		}
	}
	return out
}

var inContainer = sync.OnceValue(func() bool {
	for _, name := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(name); err == nil {
			return true
		}
	}
	return false
})

// ownServices are the hosts in our own settings: every *_URL, and what Kubernetes tells about its services.
func ownServices() []netip.Addr {
	var names []string
	for _, kv := range os.Environ() {
		name, value, _ := strings.Cut(kv, "=")
		switch {
		case strings.HasSuffix(name, "_SERVICE_HOST"):
			names = append(names, value)
		case strings.HasSuffix(name, "_URL"):
			if u, err := url.Parse(value); err == nil && u.Hostname() != "" {
				names = append(names, u.Hostname())
			}
		}
	}
	var out []netip.Addr
	for _, name := range names {
		out = append(out, addressesOf(name)...)
	}
	return out
}

type known struct {
	ips   []netip.Addr
	until time.Time
}

var (
	knownMu sync.Mutex
	knowns  = map[string]known{}
)

// addressesOf remembers the addresses of our own services for a minute. A name that is not found counts as none.
func addressesOf(name string) []netip.Addr {
	if ip, err := netip.ParseAddr(name); err == nil {
		return []netip.Addr{ip.Unmap()}
	}
	knownMu.Lock()
	k, ok := knowns[name]
	knownMu.Unlock()
	if ok && time.Now().Before(k.until) {
		return k.ips
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ips, _ := net.DefaultResolver.LookupNetIP(ctx, "ip", name)
	for i := range ips {
		ips[i] = ips[i].Unmap()
	}
	knownMu.Lock()
	knowns[name] = known{ips, time.Now().Add(time.Minute)}
	knownMu.Unlock()
	return ips
}
