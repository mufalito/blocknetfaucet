package netutil

import (
	"net/http"
	"testing"
)

func TestIsPrivateIP(t *testing.T) {
	priv := []string{
		"127.0.0.1",
		"::1",
		"::ffff:127.0.0.1",
		"::ffff:10.0.0.5",
		"10.1.2.3",
		"172.16.0.1",
		"172.31.255.254",
		"192.168.1.1",
		"169.254.169.254",
		"100.64.0.1",
		"fc00::1",
		"fe80::1",
		"",
	}
	for _, ip := range priv {
		if !IsPrivateIP(ip) {
			t.Errorf("IsPrivateIP(%q) = false, want true", ip)
		}
	}

	pub := []string{"1.1.1.1", "8.8.8.8", "172.15.0.1", "172.32.0.1", "2606:4700:4700::1111"}
	for _, ip := range pub {
		if IsPrivateIP(ip) {
			t.Errorf("IsPrivateIP(%q) = true, want false", ip)
		}
	}
}

func TestClientIPLoopbackOnlyXFF(t *testing.T) {
	// From loopback peer (Caddy at 127.0.0.1): trust X-Forwarded-For.
	req, _ := http.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "127.0.0.1:45678"
	req.Header.Set("X-Forwarded-For", "203.0.113.9, 10.0.0.1")
	if got := ClientIP(req, "X-Forwarded-For"); got != "203.0.113.9" {
		t.Errorf("loopback peer with XFF = %q, want 203.0.113.9", got)
	}

	// From IPv6 loopback peer (::1): trust X-Forwarded-For.
	req6, _ := http.NewRequest(http.MethodGet, "/", nil)
	req6.RemoteAddr = "[::1]:45678"
	req6.Header.Set("X-Forwarded-For", "2001:db8:abcd::42")
	if got := ClientIP(req6, "X-Forwarded-For"); got != "2001:db8:abcd::42" {
		t.Errorf("IPv6 loopback peer with XFF = %q, want 2001:db8:abcd::42", got)
	}

	// From non-loopback peer: spoofed X-Forwarded-For MUST be ignored!
	reqSpoof, _ := http.NewRequest(http.MethodGet, "/", nil)
	reqSpoof.RemoteAddr = "198.51.100.77:55555"
	reqSpoof.Header.Set("X-Forwarded-For", "38.51.244.10")
	if got := ClientIP(reqSpoof, "X-Forwarded-For"); got != "198.51.100.77" {
		t.Errorf("non-loopback peer spoofed XFF = %q, want socket peer 198.51.100.77", got)
	}

	// From a Docker bridge gateway peer (host -> published port -> container):
	// the peer is NOT loopback, but it is a trusted proxy by default, so the
	// forwarded client IP must be honored (regression: loopback-only trust
	// silently treated every real user as the private bridge IP).
	reqBridge, _ := http.NewRequest(http.MethodGet, "/", nil)
	reqBridge.RemoteAddr = "172.18.0.1:54321"
	reqBridge.Header.Set("X-Forwarded-For", "203.0.113.9")
	if got := ClientIP(reqBridge, "X-Forwarded-For"); got != "203.0.113.9" {
		t.Errorf("docker bridge peer with XFF = %q, want 203.0.113.9", got)
	}

	// Explicit trusted list without the bridge range: XFF ignored again.
	loopbackOnly, err := ParseTrustedProxyCIDRs("127.0.0.0/8,::1/128")
	if err != nil {
		t.Fatalf("ParseTrustedProxyCIDRs: %v", err)
	}
	if got := ClientIPWithTrusted(reqBridge, "X-Forwarded-For", loopbackOnly); got != "172.18.0.1" {
		t.Errorf("bridge peer with loopback-only trust = %q, want socket peer 172.18.0.1", got)
	}
	if _, err := ParseTrustedProxyCIDRs("not-a-cidr"); err == nil {
		t.Errorf("ParseTrustedProxyCIDRs(not-a-cidr) = nil error, want error")
	}
}

func TestSubnetKeyAndSlash24(t *testing.T) {
	if got := SubnetKey("203.0.113.5"); got != "203.0.113.5" {
		t.Errorf("IPv4 SubnetKey = %q", got)
	}
	k1 := SubnetKey("2001:db8:1:2::1")
	k2 := SubnetKey("2001:db8:1:2:ffff:ffff:ffff:ffff")
	if k1 != "2001:db8:1:2::/64" || k1 != k2 {
		t.Errorf("IPv6 /64 SubnetKey mismatch: %q vs %q", k1, k2)
	}
	if s24, ok := IPv4Slash24("203.0.113.99"); !ok || s24 != "203.0.113.0/24" {
		t.Errorf("IPv4Slash24 = (%q, %v)", s24, ok)
	}
	if _, ok := IPv4Slash24("2001:db8::1"); ok {
		t.Error("IPv4Slash24 should return false for IPv6")
	}
}
