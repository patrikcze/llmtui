package web

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"time"
)

var errTooManyRedirects = errors.New("stopped after 5 redirects")

// errBlockedAddress is a deterministic guardrail rejection: the host resolved
// only to addresses that must never be dialed. Retrying it over HTTP/1.1 would
// fail identically, so the fetch fallback skips it.
var errBlockedAddress = errors.New("host resolves to a private or local address — not allowed")

// checkURL admits only plain web URLs.
func checkURL(u *url.URL) error {
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("scheme %q is not allowed (http/https only)", u.Scheme)
	}
	if u.Hostname() == "" {
		return errors.New("URL has no host")
	}
	if u.User != nil {
		return errors.New("URL userinfo is not allowed")
	}
	return nil
}

// reservedNets are ranges the stdlib predicates below do not cover but that
// must never be dialed either: carrier-grade NAT (in practice the range where
// tailnet/VPN-internal services live), IETF protocol assignments, benchmarking,
// the reserved class-E space (which includes the broadcast address), and the
// IPv6 discard-only prefix.
var reservedNets = mustParseCIDRs(
	"100.64.0.0/10",  // RFC 6598 carrier-grade NAT / tailnet-style overlays
	"192.0.0.0/24",   // RFC 6890 IETF protocol assignments
	"198.18.0.0/15",  // RFC 2544 benchmarking
	"240.0.0.0/4",    // RFC 1112 reserved, includes 255.255.255.255
	"100::/64",       // RFC 6666 IPv6 discard-only
	"2001:2::/48",    // RFC 5180 IPv6 benchmarking
	"0.0.0.0/8",      // RFC 1122 this network
	"64:ff9b:1::/48", // RFC 8215 local-use NAT64
	"2001::/32",      // RFC 4380 Teredo: tunnels to an IPv4 address
	"2002::/16",      // RFC 3056 6to4: tunnels to an IPv4 address
)

// embeddingNets are the IPv6 ranges whose last four bytes are the IPv4
// address the traffic really goes to. (::ffff:0:0/96 is not listed: package
// net already treats those as IPv4.)
var embeddingNets = mustParseCIDRs(
	"::/96",           // RFC 4291 IPv4-compatible
	"::ffff:0:0:0/96", // RFC 2765 IPv4-translated
	"64:ff9b::/96",    // RFC 6052 NAT64
)

func mustParseCIDRs(cidrs ...string) []*net.IPNet {
	out := make([]*net.IPNet, 0, len(cidrs))
	for _, cidr := range cidrs {
		_, network, err := net.ParseCIDR(cidr)
		if err != nil {
			panic("web: invalid reserved CIDR " + cidr + ": " + err.Error())
		}
		out = append(out, network)
	}
	return out
}

// blockedIP reports whether an address must never be dialed: loopback,
// private, link-local, unique-local, multicast, unspecified, and the reserved
// ranges above. Fetching those would let a hostile page probe the user's
// machine, LAN, or overlay network.
func blockedIP(ip net.IP) bool {
	if ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	for _, network := range reservedNets {
		if network.Contains(ip) {
			return true
		}
	}
	for _, network := range embeddingNets {
		if network.Contains(ip) {
			return blockedIP(ip[len(ip)-net.IPv4len:])
		}
	}
	return false
}

// guardedDial resolves the host itself and dials a vetted IP directly, so a
// DNS answer cannot change between check and connect (rebinding).
func (c *Client) guardedDial(d *net.Dialer) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("resolve %s: %w", host, err)
		}
		return c.dialVetted(ctx, host, port, addrs, d.Timeout, func(ctx context.Context, addr string) (net.Conn, error) {
			return d.DialContext(ctx, network, addr)
		})
	}
}

// dialVetted connects to the first allowed address that answers. All attempts
// share one timeout, and each gets an equal part of what is left, so a silent
// address cannot use up the time of the next one. The host name itself is
// never dialed.
func (c *Client) dialVetted(ctx context.Context, host, port string, addrs []net.IPAddr, timeout time.Duration, dial func(ctx context.Context, addr string) (net.Conn, error)) (net.Conn, error) {
	var allowed []net.IP
	for _, a := range addrs {
		if c.allowPrivate || !blockedIP(a.IP) {
			allowed = append(allowed, a.IP)
		}
	}
	if len(allowed) == 0 {
		return nil, fmt.Errorf("resolve %s: %w", host, errBlockedAddress)
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	var firstErr error
	for i, ip := range allowed {
		attempt, cancel := ctx, context.CancelFunc(func() {})
		if deadline, ok := ctx.Deadline(); ok {
			attempt, cancel = context.WithTimeout(ctx, time.Until(deadline)/time.Duration(len(allowed)-i))
		}
		conn, err := dial(attempt, net.JoinHostPort(ip.String(), port))
		cancel()
		if err == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("connect to %s: %w", host, ctx.Err())
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return nil, firstErr
}
