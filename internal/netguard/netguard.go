// Package netguard decides which addresses the operator itself may talk to
// on behalf of a Project. A Project names the URL of its Git host and of its
// database provider; without a check, whoever can write a Project could make
// the operator, which holds tokens and sits inside the cluster, send
// requests to the cluster's own services or to a cloud's metadata address.
package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"
)

// Policy is the operator's setting. The zero value is the strict one: https
// only, public addresses only.
type Policy struct {
	// AllowInsecure accepts http:// URLs. For tests.
	AllowInsecure bool
	// AllowedHosts may be reached although they are private or inside the
	// cluster: host names exactly as they appear in the URL, single
	// addresses, or ranges such as 10.20.0.0/16.
	AllowedHosts []string
}

// ErrForbidden is returned, wrapped, for every address that is refused.
var ErrForbidden = errors.New("address not allowed")

// internalSuffixes are host names that only mean something inside a cluster
// or a private network.
var internalSuffixes = []string{".svc", ".cluster.local", ".local", ".internal", ".localhost"}

// extraPrivate are ranges net/netip does not call private but that are:
// shared address space (used for pods and nodes by some clouds), the
// "this network" range, and the ranges kept for documentation and tests.
var extraPrivate = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
}

func (p *Policy) allowedHost(host string) bool {
	if p == nil {
		return false
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, allowed := range p.AllowedHosts {
		if strings.ToLower(strings.TrimSpace(allowed)) == host && host != "" {
			return true
		}
	}
	return false
}

func (p *Policy) allowedAddress(addr netip.Addr) bool {
	if p == nil {
		return false
	}
	for _, allowed := range p.AllowedHosts {
		allowed = strings.TrimSpace(allowed)
		if prefix, err := netip.ParsePrefix(allowed); err == nil && prefix.Contains(addr) {
			return true
		}
		if single, err := netip.ParseAddr(allowed); err == nil && single.Unmap() == addr {
			return true
		}
	}
	return false
}

// publicAddress reports whether an address is one on the public internet.
func publicAddress(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() || addr.IsUnspecified() || addr.IsInterfaceLocalMulticast() {
		return false
	}
	for _, prefix := range extraPrivate {
		if prefix.Contains(addr) {
			return false
		}
	}
	// The cluster's own API, wherever it is.
	if api, err := netip.ParseAddr(os.Getenv("KUBERNETES_SERVICE_HOST")); err == nil && api.Unmap() == addr {
		return false
	}
	return true
}

// CheckURL says whether a URL a Project names may be used, in words fit to
// show to the person who wrote it. field is the name of the setting.
func (p *Policy) CheckURL(field, raw string) error {
	refuse := func(format string, args ...any) error {
		return fmt.Errorf("%s %q cannot be used: %s (%w)", field, raw, fmt.Sprintf(format, args...), ErrForbidden)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return refuse("it is not a URL such as https://api.example.com")
	}
	insecure := p != nil && p.AllowInsecure
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && insecure:
	case u.Scheme == "http":
		return refuse("it must start with https://, so that the token sent to it cannot be read on the way")
	default:
		return refuse("it must start with https://")
	}
	if u.User != nil {
		return refuse("it must not hold a user name or password")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return refuse("it must not hold a query (?...) or a fragment (#...)")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return refuse("it names no host")
	}
	if p.allowedHost(host) {
		return nil
	}
	inside := "it points inside the cluster or at a private address. The operator only talks to such a host when the person who runs the operator allows it by name (the chart's apiURLs.allowedHosts, the flag --allow-api-hosts)"
	if addr, err := netip.ParseAddr(host); err == nil {
		if !publicAddress(addr) && !p.allowedAddress(addr.Unmap()) {
			return refuse("%s", inside)
		}
		return nil
	}
	if host == "localhost" || !strings.Contains(host, ".") {
		return refuse("%s", inside)
	}
	for _, suffix := range internalSuffixes {
		if strings.HasSuffix(host, suffix) {
			return refuse("%s", inside)
		}
	}
	return nil
}

// control refuses a connection, at the moment it is made, to an address
// that is not public. It sees the address a name resolved to, so a public
// name that points at a private address is refused as well.
func (p *Policy) control(_, address string, _ syscall.RawConn) error {
	addrPort, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("%w: %s", ErrForbidden, address)
	}
	addr := addrPort.Addr().Unmap()
	if publicAddress(addr) || p.allowedAddress(addr) {
		return nil
	}
	return fmt.Errorf("%w: %s is a private or in-cluster address", ErrForbidden, addr)
}

// Client returns an HTTP client that keeps to the policy: it only connects
// to public addresses (or allowed ones), and when it is redirected to
// another host it follows without the credentials of the first.
func (p *Policy) Client(timeout time.Duration) *http.Client {
	return p.client(timeout, http.ProxyFromEnvironment)
}

// router sends each request the way the proxy settings give for it. Only
// the connection to the proxy itself, whose address is usually private, is
// not checked: there the proxy decides what can be reached. A request that
// goes out directly (NO_PROXY, or no proxy for its scheme) is checked.
type router struct {
	proxy            func(*http.Request) (*url.URL, error)
	direct, viaProxy http.RoundTripper
}

func (r router) RoundTrip(req *http.Request) (*http.Response, error) {
	proxy, err := r.proxy(req)
	if err != nil {
		return nil, err
	}
	if proxy == nil {
		return r.direct.RoundTrip(req)
	}
	return r.viaProxy.RoundTrip(req)
}

func (p *Policy) client(timeout time.Duration, proxy func(*http.Request) (*url.URL, error)) *http.Client {
	guarded := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second, Control: p.control}
	open := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	direct := &http.Transport{
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(address)
			if err == nil && p.allowedHost(host) {
				return open.DialContext(ctx, network, address)
			}
			return guarded.DialContext(ctx, network, address)
		},
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          50,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: timeout,
		ExpectContinueTimeout: time.Second,
	}
	viaProxy := direct.Clone()
	viaProxy.Proxy, viaProxy.DialContext = proxy, open.DialContext
	return &http.Client{
		Timeout:   timeout,
		Transport: router{proxy: proxy, direct: direct, viaProxy: viaProxy},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("stopped after 5 redirects")
			}
			first := via[0]
			if req.URL.Scheme != "https" && !(p != nil && p.AllowInsecure) {
				return fmt.Errorf("%w: redirected to a URL that is not https", ErrForbidden)
			}
			if !strings.EqualFold(req.URL.Host, first.URL.Host) {
				// Another host gets the request, never the token.
				for _, name := range []string{"Authorization", "Cookie", "Proxy-Authorization", "Apikey", "X-Api-Key"} {
					req.Header.Del(name)
				}
			}
			return nil
		},
	}
}
