package netutil

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

var cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

// NormalizeIP strips ports, brackets, and IPv4-mapped IPv6 prefixes.
func NormalizeIP(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(s); err == nil {
		s = host
	}
	s = strings.Trim(s, "[]")
	if addr, err := netip.ParseAddr(s); err == nil {
		return addr.Unmap().String()
	}
	return s
}

// ParseNormalizedAddr parses an IP string (with optional port/brackets) into an
// unmapped netip.Addr.
func ParseNormalizedAddr(raw string) (netip.Addr, bool) {
	s := NormalizeIP(raw)
	if s == "" {
		return netip.Addr{}, false
	}
	addr, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

// IsLoopbackIP reports whether raw is a loopback address (127.0.0.0/8 or ::1).
func IsLoopbackIP(raw string) bool {
	addr, ok := ParseNormalizedAddr(raw)
	if !ok {
		return false
	}
	return addr.IsLoopback()
}

// IsPrivateIP reports whether ip is loopback, RFC1918, IPv6 ULA, link-local,
// CGNAT (100.64.0.0/10), unspecified, or multicast. Handles IPv4-mapped IPv6.
func IsPrivateIP(raw string) bool {
	addr, ok := ParseNormalizedAddr(raw)
	if !ok {
		return strings.TrimSpace(raw) == ""
	}
	return addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsUnspecified() ||
		addr.IsMulticast() ||
		cgnatPrefix.Contains(addr)
}

// SubnetKey returns the canonical network bucket key for cooldowns, volume
// tracking, and node-only bans: exact /32 for IPv4, masked /64 CIDR for IPv6.
// This prevents IPv6 claimants from rotating host bits within a /64 allocation.
func SubnetKey(raw string) string {
	addr, ok := ParseNormalizedAddr(raw)
	if !ok {
		return NormalizeIP(raw)
	}
	if addr.Is6() {
		return netip.PrefixFrom(addr, 64).Masked().String()
	}
	return addr.String()
}

// IPv4Slash24 returns the masked /24 CIDR for an IPv4 address (e.g. "203.0.113.0/24"),
// or ("", false) for IPv6/invalid inputs.
func IPv4Slash24(raw string) (string, bool) {
	addr, ok := ParseNormalizedAddr(raw)
	if !ok || !addr.Is4() {
		return "", false
	}
	return netip.PrefixFrom(addr, 24).Masked().String(), true
}

// ClientIP extracts the client IP. When ipHeader is configured (e.g.
// X-Forwarded-For behind Cloudflare Tunnel -> Caddy -> 127.0.0.1:8097), the
// header is ONLY trusted when the socket peer (r.RemoteAddr) is loopback;
// otherwise the header is ignored to prevent spoofing and the socket peer
// address is returned directly.
func ClientIP(r *http.Request, ipHeader string) string {
	peer := NormalizeIP(r.RemoteAddr)
	if ipHeader != "" && IsLoopbackIP(peer) {
		if hv := r.Header.Get(ipHeader); hv != "" {
			first := strings.TrimSpace(strings.Split(hv, ",")[0])
			if first != "" {
				return NormalizeIP(first)
			}
		}
	}
	return peer
}

// ErrSSRFBlocked is returned when a remote fetch resolves to a private/internal IP.
var ErrSSRFBlocked = errors.New("blocked private or loopback target address")

// ValidatePublicURL ensures rawURL is an http(s) URL with a non-empty host.
func ValidatePublicURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	if u.Hostname() == "" {
		return nil, errors.New("missing host")
	}
	return u, nil
}

// NewSafeHTTPClient returns an http.Client that refuses to connect to private,
// loopback, link-local, or CGNAT IP addresses (preventing SSRF on banner URLs)
// unless allowPrivate is true (e.g. in local tests).
func NewSafeHTTPClient(timeout time.Duration, allowPrivate bool) *http.Client {
	dialer := &net.Dialer{
		Timeout:   timeout,
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if allowPrivate {
				return dialer.DialContext(ctx, network, addr)
			}
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			if len(ips) == 0 {
				return nil, errors.New("no IP addresses resolved")
			}
			for _, ip := range ips {
				if IsPrivateIP(ip.IP.String()) {
					return nil, ErrSSRFBlocked
				}
			}
			// Dial the first verified public IP directly to prevent DNS rebinding.
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
		},
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return errors.New("redirect to non-http(s) scheme blocked")
			}
			return nil
		},
	}
}
