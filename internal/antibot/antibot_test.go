package antibot

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mufalito/blocknetfaucet/internal/config"
	"github.com/mufalito/blocknetfaucet/internal/netutil"
	"github.com/mufalito/blocknetfaucet/internal/store"
)

type mockDNS struct {
	records map[string][]string
}

func (m mockDNS) LookupTXT(_ context.Context, name string) ([]string, error) {
	if r, ok := m.records[name]; ok {
		return r, nil
	}
	return nil, nil
}

func newTestEngine(t *testing.T, ipapiHandler http.HandlerFunc, dnsRecords map[string][]string) (*Engine, *store.Store) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := config.Config{
		AdminPassword:              "secret",
		TicketSecret:               "ticket-secret",
		TicketMinAgeSec:            2,
		IntelDisableRefresh:        true,
		StartupReadinessTimeoutSec: 5,
		TierCIDR:                   config.TierEnforce,
		TierASN:                    config.TierEnforce,
		TierPX11:                   config.TierEnforce,
		TierVolume:                 config.TierEnforce,
		TierVelocity:               config.TierEnforce,
		TierProbation:              config.TierOff,
		TierTicket:                 config.TierOff,
		Slash24MaxAddrs24h:         5,
		ASNMaxAddrs24h:             15,
		RiskDenyThreshold:          80,
		RiskProbThreshold:          40,
		TrustedMinClaims:           3,
	}
	eng := NewEngine(cfg, st)
	eng.DNS = mockDNS{records: dnsRecords}
	if ipapiHandler != nil {
		ts := httptest.NewServer(ipapiHandler)
		t.Cleanup(ts.Close)
		eng.IPAPIBatchURL = ts.URL
	} else {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode([]any{})
		}))
		t.Cleanup(ts.Close)
		eng.IPAPIBatchURL = ts.URL
	}
	return eng, st
}

// buildDisjointCIDRs returns n non-adjacent /32 CIDRs (every even host) so
// collapsing keeps exactly n disjoint ranges.
func buildDisjointCIDRs(n int) string {
	var sb strings.Builder
	for i := 0; i < n; i++ {
		val := i * 2
		b1 := (val >> 16) & 0xff
		b2 := (val >> 8) & 0xff
		b3 := val & 0xff
		fmt.Fprintf(&sb, "100.%d.%d.%d/32\n", 64+(b1%60), b2, b3)
	}
	return sb.String()
}

func TestRangeSetCollapseAndBinarySearch(t *testing.T) {
	rs := NewRangeSet()
	rs.AddCIDR("198.51.100.0/24")
	rs.AddCIDR("198.51.101.0/24")
	rs.AddCIDR("198.51.100.128/25")
	rs.AddCIDR("2001:db8:1::/48")
	rs.AddCIDR("2001:db8:2::/48")
	rs.Build()

	if rs.Len() != 2 {
		t.Fatalf("expected 2 collapsed ranges (1 v4 + 1 v6), got %d", rs.Len())
	}
	if !rs.Contains(netip.MustParseAddr("198.51.101.255")) {
		t.Error("expected 198.51.101.255 inside collapsed v4 range")
	}
	if rs.Contains(netip.MustParseAddr("198.51.102.0")) {
		t.Error("expected 198.51.102.0 outside v4 range")
	}
	if !rs.Contains(netip.MustParseAddr("2001:db8:2:ffff::1")) {
		t.Error("expected 2001:db8:2:ffff::1 inside collapsed v6 range")
	}
}

func TestRezmossRealURLShapeAndSafetyGates(t *testing.T) {
	bigList := buildDisjointCIDRs(5100)
	var mode int32 // 0=full valid, 1=too few files (<60%), 2=too few CIDRs (<5000)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := atomic.LoadInt32(&mode)
		switch r.URL.Path {
		case "/aws/aws_ips_merged_v4.txt":
			if m == 2 {
				_, _ = w.Write([]byte("198.51.100.0/24\n"))
				return
			}
			_, _ = w.Write([]byte(bigList))
		case "/aws/aws_ips_merged_v6.txt":
			if m == 1 {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte("2001:db8:a::/48\n"))
		case "/hetzner/hetzner_ips_merged_v4.txt":
			if m == 1 {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte("203.0.113.0/24\n"))
		case "/hetzner/hetzner_ips_merged_v6.txt":
			if m == 1 {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte("2001:db8:b::/48\n"))
		default:
			t.Errorf("unexpected rezmoss URL path: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	eng, _ := newTestEngine(t, nil, nil)
	eng.RezmossBaseURL = ts.URL
	eng.RezmossList = []string{"aws", "hetzner"}

	ctx := context.Background()
	// 1. Valid refresh (4/4 = 100% >= 60%, >5000 collapsed CIDRs) -> succeeds!
	if err := eng.RefreshRezmoss(ctx); err != nil {
		t.Fatalf("expected valid rezmoss refresh, got %v", err)
	}
	if !eng.rezmossContains(netip.MustParseAddr("203.0.113.42")) {
		t.Fatal("expected hetzner CIDR loaded from real URL path")
	}

	// 2. <60% files fetched (1/4 = 25%) -> rejected, last-good preserved!
	atomic.StoreInt32(&mode, 1)
	if err := eng.RefreshRezmoss(ctx); err == nil || !strings.Contains(err.Error(), "safety gate") {
		t.Fatalf("expected file-ratio safety gate error, got %v", err)
	}
	if !eng.rezmossContains(netip.MustParseAddr("203.0.113.42")) {
		t.Fatal("last-good rezmoss set must be preserved after file-ratio gate failure")
	}

	// 3. <5000 collapsed CIDRs -> rejected, last-good preserved!
	atomic.StoreInt32(&mode, 2)
	if err := eng.RefreshRezmoss(ctx); err == nil || !strings.Contains(err.Error(), "safety gate") {
		t.Fatalf("expected min-CIDR safety gate error, got %v", err)
	}
	if !eng.rezmossContains(netip.MustParseAddr("203.0.113.42")) {
		t.Fatal("last-good rezmoss set must be preserved after min-CIDR gate failure")
	}
}

func TestX4BNetSafetyGateNeverSwapsEmptyCIDROnASNSuccess(t *testing.T) {
	bigList := buildDisjointCIDRs(5050)
	var breakCIDRs int32

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/output/vpn/ipv4.txt":
			if atomic.LoadInt32(&breakCIDRs) == 1 {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(bigList))
		case "/output/vpn/ipv6.txt":
			if atomic.LoadInt32(&breakCIDRs) == 1 {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte("2001:db8:c::/48\n"))
		case "/output/datacenter/ipv4.txt":
			if atomic.LoadInt32(&breakCIDRs) == 1 {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte("198.51.100.0/24\n"))
		case "/output/datacenter/ipv6.txt":
			if atomic.LoadInt32(&breakCIDRs) == 1 {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte("2001:db8:d::/48\n"))
		case "/input/vpn/ASN.txt":
			_, _ = w.Write([]byte("AS9009\n"))
		case "/input/datacenter/ASN.txt":
			_, _ = w.Write([]byte("24940\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	eng, _ := newTestEngine(t, nil, nil)
	eng.X4BNetBaseURL = ts.URL

	ctx := context.Background()
	if err := eng.RefreshX4BNet(ctx); err != nil {
		t.Fatalf("initial X4BNet refresh failed: %v", err)
	}
	if !eng.x4bCIDRContains(netip.MustParseAddr("198.51.100.7")) {
		t.Fatal("expected X4BNet CIDR loaded")
	}

	// Now all 4 CIDR files 404 while ASN lists still return 200 -> MUST reject & keep last-good!
	atomic.StoreInt32(&breakCIDRs, 1)
	if err := eng.RefreshX4BNet(ctx); err == nil || !strings.Contains(err.Error(), "safety gate") {
		t.Fatalf("expected X4BNet CIDR safety gate failure even when ASN lists succeeded, got %v", err)
	}
	if !eng.x4bCIDRContains(netip.MustParseAddr("198.51.100.7")) {
		t.Fatal("X4BNet must NOT swap an empty CIDR set over last-good")
	}
}

func TestExactProductionRegexFixtures(t *testing.T) {
	ipapi := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ips []string
		_ = json.NewDecoder(r.Body).Decode(&ips)
		var out []map[string]any
		for _, ip := range ips {
			switch ip {
			case "198.51.100.1": // T-Mobile
				out = append(out, map[string]any{
					"status": "success", "query": ip, "countryCode": "US",
					"as": "AS21928 T-Mobile USA, Inc.", "asname": "T-MOBILE-AS21928",
					"hosting": false, "proxy": false, "domain": "t-mobile.com",
				})
			case "198.51.100.2": // Comcast
				out = append(out, map[string]any{
					"status": "success", "query": ip, "countryCode": "US",
					"as": "AS7922 Comcast Cable Communications, LLC", "asname": "COMCAST-7922",
					"hosting": false, "proxy": false, "domain": "comcast.net",
				})
			case "198.51.100.3": // AT&T
				out = append(out, map[string]any{
					"status": "success", "query": ip, "countryCode": "US",
					"as": "AS7018 AT&T Services, Inc.", "asname": "ATT-INTERNET4",
					"hosting": false, "proxy": false, "domain": "att.com",
				})
			case "198.51.100.4": // Shell ASN AS329211 (allocated 2021)
				out = append(out, map[string]any{
					"status": "success", "query": ip, "countryCode": "ZA",
					"as": "AS329211 Shell Telecom Ltd", "asname": "SHELL-329211",
					"hosting": false, "proxy": false, "domain": "shell329211.example",
				})
			case "198.51.100.5": // Hosting keyword ("vps")
				out = append(out, map[string]any{
					"status": "success", "query": ip, "countryCode": "DE",
					"as": "AS65001 Cheap VPS Networks", "asname": "CHEAP-VPS",
					"hosting": false, "proxy": false, "domain": "cheapvps.example",
				})
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	})

	dns := map[string][]string{
		"AS21928.asn.cymru.com":  {"21928 | US | arin | 2001-08-01 | T-MOBILE-AS21928, US"},
		"AS7922.asn.cymru.com":   {"7922 | US | arin | 1997-02-14 | COMCAST-7922, US"},
		"AS7018.asn.cymru.com":   {"7018 | US | arin | 1996-05-01 | ATT-INTERNET4, US"},
		"AS329211.asn.cymru.com": {"329211 | ZA | afrinic | 2021-07-12 | SHELL-329211, ZA"},
		"AS65001.asn.cymru.com":  {"65001 | DE | ripencc | 2015-01-01 | CHEAP-VPS, DE"},
	}

	eng, st := newTestEngine(t, ipapi, dns)
	eng.SetTestData(NewRangeSet(), NewRangeSet(), nil, nil)
	ctx := context.Background()
	now := time.Now().Unix()

	// Consumer ISPs: T-Mobile, Comcast, AT&T must all be allowed cleanly!
	for _, tc := range []struct {
		name string
		ip   string
	}{
		{"T-Mobile", "198.51.100.1"},
		{"Comcast", "198.51.100.2"},
		{"AT&T", "198.51.100.3"},
	} {
		v := eng.Evaluate(ctx, ClaimContext{IP: tc.ip, IPKey: tc.ip, Now: now})
		if !v.Allowed {
			t.Fatalf("%s (%s) must be allowed, got denied: %+v", tc.name, tc.ip, v)
		}
	}

	// Shell ASN AS329211 (allocated 2021 >= 2019) must be banned and persisted!
	vShell := eng.Evaluate(ctx, ClaimContext{IP: "198.51.100.4", IPKey: "198.51.100.4", Now: now})
	if vShell.Allowed || !strings.Contains(vShell.Reason, "cymru_shell_asn:2021") {
		t.Fatalf("shell ASN AS329211 must be banned, got %+v", vShell)
	}
	if _, banned := st.IsASNBanned(ctx, 329211, now); !banned {
		t.Fatal("AS329211 should be persisted in banned_asns")
	}

	// Hosting regex fixture ("vps") must be banned!
	vHost := eng.Evaluate(ctx, ClaimContext{IP: "198.51.100.5", IPKey: "198.51.100.5", Now: now})
	if vHost.Allowed || vHost.Reason != "hosting_keyword" {
		t.Fatalf("hosting regex fixture must be banned, got %+v", vHost)
	}
}

func TestVerdictPrecedenceAndAllTiers(t *testing.T) {
	ipapi := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ips []string
		_ = json.NewDecoder(r.Body).Decode(&ips)
		var out []map[string]any
		for _, ip := range ips {
			switch ip {
			case "198.51.100.10": // Consumer ISP (Comcast)
				out = append(out, map[string]any{
					"status": "success", "query": ip, "country": "United States", "countryCode": "US",
					"as": "AS7922 Comcast Cable Communications, LLC", "asname": "COMCAST-7922",
					"hosting": false, "proxy": false, "domain": "comcast.net",
				})
			case "198.51.100.20": // Tier-1 Never-Ban ASN (AS15169 Google)
				out = append(out, map[string]any{
					"status": "success", "query": ip, "country": "United States", "countryCode": "US",
					"as": "AS15169 Google LLC", "asname": "GOOGLE",
					"hosting": false, "proxy": false, "domain": "google.com",
				})
			case "198.51.100.30": // Shell ASN allocated in 2022 via Cymru
				out = append(out, map[string]any{
					"status": "success", "query": ip, "country": "Germany", "countryCode": "DE",
					"as": "AS210001 ShellNet Ltd", "asname": "SHELLNET",
					"hosting": false, "proxy": false, "domain": "shellnet.example",
				})
			case "198.51.100.40": // X4BNet banned ASN
				out = append(out, map[string]any{
					"status": "success", "query": ip, "country": "France", "countryCode": "FR",
					"as": "AS9009 M247 Europe", "asname": "M247",
					"hosting": false, "proxy": false, "domain": "m247.com",
				})
			case "198.51.100.50", "198.51.100.51": // Two IPs on same old consumer ASN; .50 is PX11 RES proxy
				out = append(out, map[string]any{
					"status": "success", "query": ip, "country": "Canada", "countryCode": "CA",
					"as": "AS812 Rogers Cable Broadband", "asname": "ROGERS-CABLE",
					"hosting": false, "proxy": false, "domain": "rogers.com",
				})
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	})

	dns := map[string][]string{
		"AS7922.asn.cymru.com":   {"7922 | US | arin | 1997-02-14 | COMCAST-7922, US"},
		"AS15169.asn.cymru.com":  {"15169 | US | arin | 2000-03-30 | GOOGLE, US"},
		"AS210001.asn.cymru.com": {"210001 | DE | ripencc | 2022-05-01 | SHELLNET, DE"},
		"AS812.asn.cymru.com":    {"812 | CA | arin | 1995-01-01 | ROGERS-CABLE, CA"},
	}

	eng, st := newTestEngine(t, ipapi, dns)

	rez := NewRangeSet()
	rez.AddCIDR("203.0.113.0/24")
	rez.AddCIDR("38.51.244.0/24") // deliberately in DC list to verify exemption precedence!
	rez.Build()

	px11, err := ParsePX11CSV(strings.NewReader("ip_from,ip_to,proxy_type\n198.51.100.50,198.51.100.50,RES\n"))
	if err != nil {
		t.Fatal(err)
	}
	eng.SetTestData(rez, NewRangeSet(), map[uint32]string{9009: "x4bnet:vpn"}, px11)

	ctx := context.Background()
	now := time.Now().Unix()

	// 1. Exempt CIDR allow.
	if v := eng.Evaluate(ctx, ClaimContext{IP: "38.51.244.55", IPKey: "38.51.244.55", Now: now}); !v.Allowed || !v.Exempt {
		t.Fatalf("exempt IPv4 should be allowed, got %+v", v)
	}
	if v := eng.Evaluate(ctx, ClaimContext{IP: "2a0d:5940:112:119::99", IPKey: "2a0d:5940:112:119::/64", Now: now}); !v.Allowed || !v.Exempt {
		t.Fatalf("exempt IPv6 should be allowed, got %+v", v)
	}
	if v := eng.Evaluate(ctx, ClaimContext{IP: "89.117.134.123", IPKey: "89.117.134.123", Now: now}); !v.Allowed || !v.Exempt {
		t.Fatalf("exempt /32 should be allowed, got %+v", v)
	}

	// 2. Datacenter CIDR deny.
	if v := eng.Evaluate(ctx, ClaimContext{IP: "203.0.113.5", IPKey: "203.0.113.5", Now: now}); v.Allowed || v.Tier != "cidr" {
		t.Fatalf("datacenter CIDR expected deny/cidr, got %+v", v)
	}

	// 3. Consumer ISP allow.
	if v := eng.Evaluate(ctx, ClaimContext{IP: "198.51.100.10", IPKey: "198.51.100.10", Now: now}); !v.Allowed {
		t.Fatalf("consumer ISP should be allowed, got %+v", v)
	}

	// 4. Never-ban tier-1 ASN allow.
	if v := eng.Evaluate(ctx, ClaimContext{IP: "198.51.100.20", IPKey: "198.51.100.20", Now: now}); !v.Allowed {
		t.Fatalf("never-ban ASN 15169 should be allowed, got %+v", v)
	}

	// 5. Cymru shell ASN (>=2019) deny + persisted in banned_asns.
	if v := eng.Evaluate(ctx, ClaimContext{IP: "198.51.100.30", IPKey: "198.51.100.30", Now: now}); v.Allowed || !strings.Contains(v.Reason, "cymru_shell_asn") {
		t.Fatalf("shell ASN >=2019 expected deny, got %+v", v)
	}
	if _, banned := st.IsASNBanned(ctx, 210001, now); !banned {
		t.Error("expected shell ASN 210001 persisted in banned_asns")
	}

	// 6. X4BNet banned ASN deny.
	if v := eng.Evaluate(ctx, ClaimContext{IP: "198.51.100.40", IPKey: "198.51.100.40", Now: now}); v.Allowed || v.Tier != "asn" {
		t.Fatalf("X4BNet banned ASN expected deny/asn, got %+v", v)
	}

	// 7. PX11 RES node-only ban: .50 denied, ASN 812 NOT banned, .51 still allowed!
	if v := eng.Evaluate(ctx, ClaimContext{IP: "198.51.100.50", IPKey: "198.51.100.50", Now: now}); v.Allowed || v.Tier != "px11" {
		t.Fatalf("PX11 RES node expected deny/px11, got %+v", v)
	}
	if _, banned := st.IsASNBanned(ctx, 812, now); banned {
		t.Fatal("PX11 RES must NEVER ban the ASN!")
	}
	if v := eng.Evaluate(ctx, ClaimContext{IP: "198.51.100.51", IPKey: "198.51.100.51", Now: now}); !v.Allowed {
		t.Fatalf("sibling IP on same ASN after PX11 node-only ban must be allowed, got %+v", v)
	}
}

func TestStaleFailedCIDRRefreshKeepsLastGood(t *testing.T) {
	var failMode int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.LoadInt32(&failMode) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte("198.51.100.0/24\n"))
	}))
	defer ts.Close()

	eng, _ := newTestEngine(t, nil, nil)
	eng.RezmossBaseURL = ts.URL
	eng.RezmossList = []string{"aws"}
	eng.MinRezmossCIDRs = 1

	ctx := context.Background()
	if err := eng.RefreshRezmoss(ctx); err != nil {
		t.Fatalf("initial refresh failed: %v", err)
	}
	if !eng.rezmossContains(netip.MustParseAddr("198.51.100.42")) {
		t.Fatal("expected CIDR loaded after initial refresh")
	}

	atomic.StoreInt32(&failMode, 1)
	if err := eng.RefreshRezmoss(ctx); err == nil {
		t.Fatal("expected error on failed refresh")
	}
	if !eng.rezmossContains(netip.MustParseAddr("198.51.100.42")) {
		t.Fatal("last-good CIDR list must be preserved on refresh failure")
	}
	eng.Now = func() time.Time { return time.Now().Add(72 * time.Hour) }
	h := eng.HealthStatus(ctx)
	if !h.Sources["rezmoss"].Stale || h.Sources["rezmoss"].LastErr == "" {
		t.Fatalf("expected stale=true and non-empty lastErr, got %+v", h.Sources["rezmoss"])
	}
}

func TestClaimTicketSingleUseAndMinAge(t *testing.T) {
	eng, _ := newTestEngine(t, nil, nil)
	ctx := context.Background()
	ipKey := netutil.SubnetKey("198.51.100.99")
	t0 := int64(1700000000)

	ticket, cdata, err := eng.MintClaimTicket(ipKey, "sess-1", t0)
	if err != nil {
		t.Fatal(err)
	}
	if len(cdata) != 32 {
		t.Fatalf("expected 32-hex cdata, got %q", cdata)
	}
	// Too fast (1s < 2s)
	if err := eng.VerifyClaimTicket(ctx, ticket, ipKey, t0+1); err == nil {
		t.Fatal("expected too_fast rejection")
	}
	// Wrong IP
	if err := eng.VerifyClaimTicket(ctx, ticket, "203.0.113.1", t0+5); err == nil {
		t.Fatal("expected ip_mismatch rejection")
	}
	// Valid first use
	if err := eng.VerifyClaimTicket(ctx, ticket, ipKey, t0+5); err != nil {
		t.Fatalf("expected valid ticket, got %v", err)
	}
	// Replay rejected
	if err := eng.VerifyClaimTicket(ctx, ticket, ipKey, t0+6); err == nil {
		t.Fatal("expected replayed ticket rejection")
	}
}

func TestLiveRezmossAndX4BNet(t *testing.T) {
	if os.Getenv("LIVE_INTEL_TEST") != "1" {
		t.Skip("set LIVE_INTEL_TEST=1 to run live GitHub intel refresh check")
	}
	eng, _ := newTestEngine(t, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	if err := eng.RefreshRezmoss(ctx); err != nil {
		t.Fatalf("live rezmoss refresh failed: %v", err)
	}
	if err := eng.RefreshX4BNet(ctx); err != nil {
		t.Fatalf("live x4bnet refresh failed: %v", err)
	}
	ready, reason := eng.IsReadyForPayouts(time.Now().Unix())
	if !ready {
		t.Fatalf("expected readyForPayouts=true after live refresh, got false (%s)", reason)
	}
}
