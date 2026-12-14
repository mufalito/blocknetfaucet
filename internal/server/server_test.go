package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mufalito/blocknetfaucet/internal/antibot"
	"github.com/mufalito/blocknetfaucet/internal/config"
	"github.com/mufalito/blocknetfaucet/internal/gateway"
	"github.com/mufalito/blocknetfaucet/internal/store"
)

func newTestEnv(t *testing.T, payoutDelay time.Duration) (*Server, *httptest.Server, *int32) {
	t.Helper()
	var payoutCount int32

	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/payouts":
			if payoutDelay > 0 {
				time.Sleep(payoutDelay)
			}
			n := atomic.AddInt32(&payoutCount, 1)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"txid": "txid_000000000000000" + itoa64(int64(n)),
			})
		case "/api/v1/auth/challenge":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"nonce":   "nonce-123",
				"message": "Sign in to BNT Faucet: nonce-123",
			})
		case "/api/v1/auth/verify":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["signature"] == "valid-sig" {
				_ = json.NewEncoder(w).Encode(map[string]bool{"verified": true})
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(gw.Close)

	mockIPAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ips []string
		_ = json.NewDecoder(r.Body).Decode(&ips)
		var out []map[string]any
		for _, ip := range ips {
			out = append(out, map[string]any{
				"status": "success", "query": ip, "country": "United States", "countryCode": "US",
				"as": "AS7922 Comcast Cable", "asname": "COMCAST-7922",
				"hosting": false, "proxy": false, "domain": "comcast.net",
			})
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(mockIPAPI.Close)

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.SeedWithOptions("0.1", "5", false); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{
		Port:                       8097,
		GatewayURL:                 gw.URL,
		PayoutAPIKey:               "test-payout-key",
		AuthAPIKey:                 "test-auth-key",
		AdminPassword:              "super-secret-password",
		IPHeader:                   "X-Forwarded-For",
		AmountBNTSeed:              "0.1",
		HourlyCapBNTSeed:           "5",
		DBPath:                     ":memory:",
		StaticDir:                  t.TempDir(),
		ClientDistDir:              t.TempDir(),
		IntelDisableRefresh:        true,
		StartupReadinessTimeoutSec: 5,
		TierCIDR:                   config.TierEnforce,
		TierASN:                    config.TierEnforce,
		TierPX11:                   config.TierEnforce,
		TierVolume:                 config.TierEnforce,
		TierVelocity:               config.TierEnforce,
		TierProbation:              config.TierOff,
		TierTicket:                 config.TierOff,
		TicketSecret:               "test-ticket-secret",
		TicketMinAgeSec:            2,
		PayoutMinIntervalMs:        0,
		CircuitBreakerMax10m:       50,
		CircuitBreakerCoolSec:      900,
		VolumeMaxHits6h:            100,
		Slash24MaxAddrs24h:         50,
		ASNMaxAddrs24h:             50,
		ProbationDelayMs:           20,
		RiskDenyThreshold:          80,
		RiskProbThreshold:          40,
		TrustedMinClaims:           3,
	}
	srv := New(cfg, st)
	srv.FailDelay = 0
	srv.Antibot.IPAPIBatchURL = mockIPAPI.URL
	srv.Antibot.DNS = emptyDNS{}
	// Mark CIDR lists as freshly loaded for standard integration tests.
	srv.Antibot.SetTestData(antibot.NewRangeSet(), antibot.NewRangeSet(), nil, nil)
	return srv, gw, &payoutCount
}

type emptyDNS struct{}

func (emptyDNS) LookupTXT(_ context.Context, _ string) ([]string, error) { return nil, nil }

func doJSON(t *testing.T, h http.Handler, method, path string, body any, ip string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	return doJSONWithPeer(t, h, method, path, body, "127.0.0.1:40000", ip, cookies...)
}

func doJSONWithPeer(t *testing.T, h http.Handler, method, path string, body any, remoteAddr, xff string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.RemoteAddr = remoteAddr
	req.Header.Set("Content-Type", "application/json")
	if xff != "" {
		req.Header.Set("X-Forwarded-For", xff)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestStartupReadinessAndStaleCIDRReturns503(t *testing.T) {
	srv, _, payoutCount := newTestEnv(t, 0)
	// Simulate cold start before initial CIDR refresh has completed.
	srv.Antibot.SetTestTimestamps(0, 0)
	h := srv.Handler()

	// Liveness (/healthz) and public config (/api/config) MUST still return 200!
	hz := doJSON(t, h, http.MethodGet, "/healthz", nil, "198.51.100.10")
	if hz.Code != http.StatusOK {
		t.Fatalf("/healthz must stay 200 during warmup, got %d", hz.Code)
	}
	var hzBody struct {
		OK              bool `json:"ok"`
		ReadyForPayouts bool `json:"readyForPayouts"`
	}
	_ = json.Unmarshal(hz.Body.Bytes(), &hzBody)
	if !hzBody.OK || hzBody.ReadyForPayouts {
		t.Fatalf("expected ok=true readyForPayouts=false during warmup, got %+v", hzBody)
	}

	cfgRec := doJSON(t, h, http.MethodGet, "/api/config", nil, "198.51.100.10")
	if cfgRec.Code != http.StatusOK {
		t.Fatalf("/api/config must stay 200 during warmup, got %d", cfgRec.Code)
	}

	// Readiness (/readyz) and /api/drip MUST return 503 with zero payouts!
	rz := doJSON(t, h, http.MethodGet, "/readyz", nil, "198.51.100.10")
	if rz.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz expected 503 during warmup, got %d", rz.Code)
	}
	dripCold := doJSON(t, h, http.MethodPost, "/api/drip", map[string]string{
		"address": "BNT_WARMUP_ADDR_111111111111111",
	}, "198.51.100.10")
	if dripCold.Code != http.StatusServiceUnavailable {
		t.Fatalf("/api/drip expected 503 during warmup, got %d: %s", dripCold.Code, dripCold.Body.String())
	}
	if atomic.LoadInt32(payoutCount) != 0 {
		t.Fatal("no payout should occur while lists are empty")
	}

	// Load lists -> /readyz and /api/drip now succeed!
	now := srv.nowSec()
	srv.Antibot.SetTestTimestamps(now, now)
	if rzOK := doJSON(t, h, http.MethodGet, "/readyz", nil, "198.51.100.10"); rzOK.Code != http.StatusOK {
		t.Fatalf("/readyz expected 200 once loaded, got %d", rzOK.Code)
	}
	if dripOK := doJSON(t, h, http.MethodPost, "/api/drip", map[string]string{
		"address": "BNT_WARMUP_ADDR_111111111111111",
	}, "198.51.100.10"); dripOK.Code != http.StatusOK {
		t.Fatalf("/api/drip expected 200 once loaded, got %d: %s", dripOK.Code, dripOK.Body.String())
	}

	// Lists go stale (>48h old) -> /healthz stays 200, /readyz and /api/drip return 503!
	srv.Antibot.SetTestTimestamps(now-72*3600, now)
	if hzStale := doJSON(t, h, http.MethodGet, "/healthz", nil, "198.51.100.11"); hzStale.Code != http.StatusOK {
		t.Fatalf("/healthz must stay 200 when stale, got %d", hzStale.Code)
	}
	if dripStale := doJSON(t, h, http.MethodPost, "/api/drip", map[string]string{
		"address": "BNT_STALE_ADDR_2222222222222222",
	}, "198.51.100.11"); dripStale.Code != http.StatusServiceUnavailable {
		t.Fatalf("/api/drip expected 503 when CIDR list stale, got %d", dripStale.Code)
	}
}

func TestEnforcedTicketAndTurnstileCdataBinding(t *testing.T) {
	srv, _, payoutCount := newTestEnv(t, 0)
	clock := time.Unix(1700000000, 0)
	srv.Now = func() time.Time { return clock }
	srv.Antibot.Now = func() time.Time { return clock }
	srv.Antibot.SetTestTimestamps(clock.Unix(), clock.Unix())

	// Enforce BOTH claim ticket and Turnstile action+cdata binding!
	srv.Antibot.Cfg.TierTicket = config.TierEnforce
	srv.Turnstile.Secret = "ts-secret"
	srv.Turnstile.BindCdata = true

	var tsReturnCdata string
	tsMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"action":  gateway.TurnstileActionDrip,
			"cdata":   tsReturnCdata,
		})
	}))
	defer tsMock.Close()
	srv.Turnstile.Endpoint = tsMock.URL
	h := srv.Handler()

	// 1. Mint claim ticket (as the React client does on page load).
	tRec := doJSON(t, h, http.MethodPost, "/api/claim-ticket", nil, "198.51.100.88")
	if tRec.Code != http.StatusOK {
		t.Fatalf("/api/claim-ticket expected 200, got %d", tRec.Code)
	}
	var tResp struct {
		Ticket    string `json:"ticket"`
		MinAgeSec int    `json:"minAgeSec"`
		Action    string `json:"action"`
		Cdata     string `json:"cdata"`
	}
	_ = json.Unmarshal(tRec.Body.Bytes(), &tResp)
	if tResp.Ticket == "" || tResp.Action != gateway.TurnstileActionDrip || len(tResp.Cdata) != 32 {
		t.Fatalf("unexpected claim-ticket response: %+v", tResp)
	}

	// 2. Without ticket -> 400!
	noTicket := doJSON(t, h, http.MethodPost, "/api/drip", map[string]string{
		"address":        "BNT_TICKET_ADDR_111111111111111",
		"turnstileToken": "tok",
	}, "198.51.100.88")
	if noTicket.Code != http.StatusBadRequest {
		t.Fatalf("missing ticket expected 400, got %d", noTicket.Code)
	}

	// Advance clock past TicketMinAgeSec.
	clock = clock.Add(5 * time.Second)

	// 3. Mismatched Turnstile cdata -> 400 (no payout)!
	tsReturnCdata = "00000000000000000000000000000000"
	badCdata := doJSON(t, h, http.MethodPost, "/api/drip", map[string]string{
		"address":        "BNT_TICKET_ADDR_111111111111111",
		"turnstileToken": "tok",
		"claimTicket":    tResp.Ticket,
	}, "198.51.100.88")
	if badCdata.Code != http.StatusBadRequest {
		t.Fatalf("mismatched cdata expected 400, got %d", badCdata.Code)
	}
	if atomic.LoadInt32(payoutCount) != 0 {
		t.Fatal("mismatched cdata must not pay")
	}

	// 4. Fresh ticket + matching cdata -> 200 OK!
	tRec2 := doJSON(t, h, http.MethodPost, "/api/claim-ticket", nil, "198.51.100.88")
	_ = json.Unmarshal(tRec2.Body.Bytes(), &tResp)
	clock = clock.Add(5 * time.Second)
	tsReturnCdata = tResp.Cdata

	goodDrip := doJSON(t, h, http.MethodPost, "/api/drip", map[string]string{
		"address":        "BNT_TICKET_ADDR_111111111111111",
		"turnstileToken": "tok",
		"claimTicket":    tResp.Ticket,
	}, "198.51.100.88")
	if goodDrip.Code != http.StatusOK {
		t.Fatalf("valid ticket+cdata expected 200, got %d: %s", goodDrip.Code, goodDrip.Body.String())
	}
	if atomic.LoadInt32(payoutCount) != 1 {
		t.Fatalf("expected 1 payout, got %d", *payoutCount)
	}

	// 5. Replaying the same ticket -> 400!
	replay := doJSON(t, h, http.MethodPost, "/api/drip", map[string]string{
		"address":        "BNT_TICKET_ADDR_222222222222222",
		"turnstileToken": "tok",
		"claimTicket":    tResp.Ticket,
	}, "198.51.100.88")
	if replay.Code != http.StatusBadRequest {
		t.Fatalf("replayed ticket expected 400, got %d", replay.Code)
	}
}

func TestDripAtomicDailyCapAndConcurrentRaceProtection(t *testing.T) {
	srv, _, payoutCount := newTestEnv(t, 60*time.Millisecond)
	_ = srv.Store.UpdateSettings(context.Background(), map[string]string{
		"blocked_countries": "",
		"daily_cap_bnt":     "0.3",
		"hourly_cap_bnt":    "5",
		"amount_bnt":        "0.1",
	})
	h := srv.Handler()

	var wg sync.WaitGroup
	var okCount, capCount int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		idx := i
		go func() {
			defer wg.Done()
			addr := "BNT_ADDR_CONCURRENT_0000000000" + itoa64(int64(idx))
			ip := "198.51.100." + itoa64(int64(10+idx))
			rec := doJSON(t, h, http.MethodPost, "/api/drip", map[string]string{"address": addr}, ip)
			switch rec.Code {
			case http.StatusOK:
				atomic.AddInt32(&okCount, 1)
			case http.StatusTooManyRequests:
				atomic.AddInt32(&capCount, 1)
			}
		}()
	}
	wg.Wait()

	if okCount != 3 || capCount != 5 || atomic.LoadInt32(payoutCount) != 3 {
		t.Fatalf("atomic daily cap failed: ok=%d 429=%d payouts=%d", okCount, capCount, *payoutCount)
	}
}

func TestIPv6Slash64RotationAndSpoofedXFFIgnored(t *testing.T) {
	srv, _, _ := newTestEnv(t, 0)
	h := srv.Handler()

	rec1 := doJSON(t, h, http.MethodPost, "/api/drip", map[string]string{"address": "BNT_V6_ADDR_1111111111111111111"}, "2001:db8:aaaa:bbbb::1")
	if rec1.Code != http.StatusOK {
		t.Fatalf("first IPv6 claim expected 200, got %d: %s", rec1.Code, rec1.Body.String())
	}
	rec2 := doJSON(t, h, http.MethodPost, "/api/drip", map[string]string{"address": "BNT_V6_ADDR_2222222222222222222"}, "2001:db8:aaaa:bbbb::9999")
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("IPv6 /64 rotation expected 429, got %d: %s", rec2.Code, rec2.Body.String())
	}

	_ = srv.Store.AddBan(context.Background(), "ip", "203.0.113.88", "test", srv.nowSec())
	recSpoof := doJSONWithPeer(t, h, http.MethodPost, "/api/drip",
		map[string]string{"address": "BNT_SPOOF_ADDR_111111111111111"},
		"203.0.113.88:51234", "38.51.244.10")
	if recSpoof.Code != http.StatusForbidden {
		t.Fatalf("spoofed XFF from non-loopback peer should be blocked (403), got %d: %s", recSpoof.Code, recSpoof.Body.String())
	}
}

func TestTurnstileFailureNoPayout(t *testing.T) {
	srv, _, payoutCount := newTestEnv(t, 0)
	tsMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "error-codes": []string{"invalid-input-response"}})
	}))
	defer tsMock.Close()

	srv.Turnstile.Secret = "turnstile-secret"
	srv.Turnstile.Endpoint = tsMock.URL
	h := srv.Handler()

	rec := doJSON(t, h, http.MethodPost, "/api/drip", map[string]string{
		"address":        "BNT_TS_FAIL_1111111111111111111",
		"turnstileToken": "bad-token",
	}, "198.51.100.77")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("Turnstile failure expected 400, got %d", rec.Code)
	}
	if atomic.LoadInt32(payoutCount) != 0 {
		t.Fatalf("Turnstile failure must NEVER trigger payout, got %d payouts", *payoutCount)
	}
}

func TestVolumeBanAndProbationAndShadowMode(t *testing.T) {
	srv, _, _ := newTestEnv(t, 0)
	srv.Cfg.VolumeMaxHits6h = 5
	srv.Antibot.Cfg.VolumeMaxHits6h = 5
	h := srv.Handler()

	for i := 0; i < 5; i++ {
		rec := doJSON(t, h, http.MethodGet, "/api/recent", nil, "198.51.100.200")
		if rec.Code != http.StatusOK {
			t.Fatalf("hit #%d expected 200, got %d", i+1, rec.Code)
		}
	}
	recBlocked := doJSON(t, h, http.MethodGet, "/api/recent", nil, "198.51.100.200")
	if recBlocked.Code != http.StatusTooManyRequests {
		t.Fatalf("6th hit exceeding volume limit expected 429, got %d", recBlocked.Code)
	}
	for i := 0; i < 8; i++ {
		rec := doJSON(t, h, http.MethodGet, "/api/recent", nil, "89.117.134.123")
		if rec.Code != http.StatusOK {
			t.Fatalf("exempt IP must never be volume-banned, got %d", rec.Code)
		}
	}

	rez := antibot.NewRangeSet()
	rez.AddCIDR("203.0.113.0/24")
	rez.Build()
	srv.Antibot.SetTestData(rez, antibot.NewRangeSet(), nil, nil)
	srv.Antibot.Cfg.TierCIDR = config.TierShadow

	recShadow := doJSON(t, h, http.MethodPost, "/api/drip", map[string]string{
		"address": "BNT_SHADOW_ADDR_11111111111111",
	}, "203.0.113.55")
	if recShadow.Code != http.StatusOK {
		t.Fatalf("shadow mode expected 200, got %d: %s", recShadow.Code, recShadow.Body.String())
	}
	_, wouldBlocks, _, _ := srv.Store.AntibotEventSummary(context.Background(), srv.nowSec()-3600)
	if wouldBlocks == 0 {
		t.Fatal("expected shadow mode would_block event recorded in antibot_events")
	}

	srv.Antibot.Cfg.TierCIDR = config.TierOff
	srv.Antibot.Cfg.TierProbation = config.TierEnforce
	srv.Cfg.ProbationDelayMs = 15
	recProb := doJSON(t, h, http.MethodPost, "/api/drip", map[string]string{
		"address": "BNT_PROB_ADDR_1111111111111111",
	}, "198.51.100.222")
	if recProb.Code != http.StatusOK {
		t.Fatalf("clean first-seen probation expected 200 after re-verdict, got %d: %s", recProb.Code, recProb.Body.String())
	}
	_, _, probations, _ := srv.Store.AntibotEventSummary(context.Background(), srv.nowSec()-3600)
	if probations == 0 {
		t.Fatal("expected probation event recorded")
	}
}

func TestRequireSignedClaimMitigatesStealthRotation(t *testing.T) {
	srv, _, _ := newTestEnv(t, 0)
	_ = srv.Store.UpdateSettings(context.Background(), map[string]string{
		"require_signed_claim": "1",
	})
	h := srv.Handler()

	rec := doJSON(t, h, http.MethodPost, "/api/drip", map[string]string{
		"address": "BNT_STEALTH_1111111111111111111",
	}, "198.51.100.120")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("require_signed_claim expected 401 when unsigned, got %d", rec.Code)
	}

	verRec := doJSON(t, h, http.MethodPost, "/api/auth/verify", map[string]string{
		"nonce": "nonce-123", "address": "BNT_WALLET_ID_1111111111111111", "signature": "valid-sig",
	}, "198.51.100.120")
	if verRec.Code != http.StatusOK {
		t.Fatalf("wallet sign-in expected 200, got %d", verRec.Code)
	}
	cookies := verRec.Result().Cookies()

	rec1 := doJSON(t, h, http.MethodPost, "/api/drip", map[string]string{
		"address": "BNT_STEALTH_A_1111111111111111",
	}, "198.51.100.120", cookies...)
	if rec1.Code != http.StatusOK {
		t.Fatalf("first signed claim expected 200, got %d: %s", rec1.Code, rec1.Body.String())
	}

	rec2 := doJSON(t, h, http.MethodPost, "/api/drip", map[string]string{
		"address": "BNT_STEALTH_B_2222222222222222",
	}, "198.51.100.121", cookies...)
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("stealth address rotation with same wallet expected 429, got %d: %s", rec2.Code, rec2.Body.String())
	}
}

func TestAdminAuthSettingsReferralsAndDashboard(t *testing.T) {
	srv, _, _ := newTestEnv(t, 0)
	h := srv.Handler()

	for i := 0; i < 5; i++ {
		rec := doJSON(t, h, http.MethodPost, "/api/admin/login", map[string]string{"password": "wrong"}, "203.0.113.1")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("bad password #%d expected 401, got %d", i+1, rec.Code)
		}
	}
	rec := doJSON(t, h, http.MethodPost, "/api/admin/login", map[string]string{"password": "super-secret-password"}, "203.0.113.1")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("locked out IP expected 429, got %d", rec.Code)
	}

	loginRec := doJSON(t, h, http.MethodPost, "/api/admin/login", map[string]string{"password": "super-secret-password"}, "203.0.113.2")
	if loginRec.Code != http.StatusOK {
		t.Fatalf("admin login expected 200, got %d", loginRec.Code)
	}
	adminCookies := loginRec.Result().Cookies()

	abRec := doJSON(t, h, http.MethodGet, "/api/admin/antibot", nil, "203.0.113.2", adminCookies...)
	if abRec.Code != http.StatusOK {
		t.Fatalf("/api/admin/antibot expected 200, got %d", abRec.Code)
	}
	hzRec := doJSON(t, h, http.MethodGet, "/healthz", nil, "203.0.113.2")
	if hzRec.Code != http.StatusOK {
		t.Fatalf("/healthz expected 200, got %d", hzRec.Code)
	}

	referrer := "BNT_REFERRER_111111111111111111"
	verRec := doJSON(t, h, http.MethodPost, "/api/auth/verify", map[string]string{
		"nonce": "nonce-123", "address": referrer, "signature": "valid-sig",
	}, "203.0.113.3")
	if verRec.Code != http.StatusOK {
		t.Fatalf("wallet verify expected 200, got %d", verRec.Code)
	}
	userCookies := verRec.Result().Cookies()

	dashRec := doJSON(t, h, http.MethodGet, "/api/me/dashboard", nil, "203.0.113.3", userCookies...)
	var dash struct {
		Referral struct {
			Code string `json:"code"`
		} `json:"referral"`
	}
	_ = json.Unmarshal(dashRec.Body.Bytes(), &dash)
	if len(dash.Referral.Code) != 10 {
		t.Fatalf("expected 10-hex ref code, got %q", dash.Referral.Code)
	}

	refRec := doJSON(t, h, http.MethodGet, "/api/ref/"+dash.Referral.Code, nil, "203.0.113.4")
	refCookies := refRec.Result().Cookies()
	referee := "BNT_REFEREE_2222222222222222222"
	dripRec := doJSON(t, h, http.MethodPost, "/api/drip", map[string]string{"address": referee}, "203.0.113.4", refCookies...)
	if dripRec.Code != http.StatusOK {
		t.Fatalf("referee drip expected 200, got %d: %s", dripRec.Code, dripRec.Body.String())
	}

	appRec := doJSON(t, h, http.MethodPost, "/api/admin/referrals/approve", map[string]string{"referee": referee}, "203.0.113.2", adminCookies...)
	if appRec.Code != http.StatusOK {
		t.Fatalf("approve expected 200, got %d", appRec.Code)
	}
	payRec := doJSON(t, h, http.MethodPost, "/api/admin/referrals/pay", map[string]string{"referrer": referrer}, "203.0.113.2", adminCookies...)
	if payRec.Code != http.StatusOK {
		t.Fatalf("referral pay expected 200, got %d", payRec.Code)
	}
	payAgain := doJSON(t, h, http.MethodPost, "/api/admin/referrals/pay", map[string]string{"referrer": referrer}, "203.0.113.2", adminCookies...)
	if payAgain.Code != http.StatusBadRequest {
		t.Fatalf("second referral pay expected 400, got %d", payAgain.Code)
	}
}
