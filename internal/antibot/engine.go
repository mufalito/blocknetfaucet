package antibot

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mufalito/blocknetfaucet/internal/config"
	"github.com/mufalito/blocknetfaucet/internal/gateway"
	"github.com/mufalito/blocknetfaucet/internal/netutil"
	"github.com/mufalito/blocknetfaucet/internal/store"
)

const (
	rezmossRefreshInterval = 24 * time.Hour
	x4bnetRefreshInterval  = 24 * time.Hour
	px11RefreshInterval    = 25 * 24 * time.Hour
	rezmossMaxAgeSec       = 48 * 3600
	x4bnetMaxAgeSec        = 48 * 3600
	px11MaxAgeSec          = 35 * 86400
	ticketMaxAgeSec        = 600

	// Refresh safety gates: never swap a partial or empty CIDR set over last-good.
	DefaultMinFetchRatio = 0.60
	DefaultMinCIDRs      = 5000
)

// Engine coordinates all in-process anti-bot intel, refresh loops, volume bans,
// payout rate-limiting, velocity circuit breaking, webhooks, and claim tickets.
type Engine struct {
	Cfg   config.Config
	Store *store.Store
	HTTP  *http.Client
	DNS   TXTResolver
	Now   func() time.Time

	// Overrideable URLs & safety thresholds for tests or mirrors.
	RezmossBaseURL      string
	RezmossList         []string
	X4BNetBaseURL       string
	IPAPIBatchURL       string
	PX11BaseURL         string
	MinRezmossFileRatio float64
	MinRezmossCIDRs     int
	MinX4BFileRatio     float64
	MinX4BCIDRs         int

	exemptSet *RangeSet

	mu            sync.RWMutex
	rezmossSet    *RangeSet
	rezmossStatus SourceStatus
	x4bCIDRSet    *RangeSet
	x4bASNs       map[uint32]string
	x4bStatus     SourceStatus
	px11Set       *ProxyRangeSet
	px11Status    SourceStatus

	// Payout queue rate limiter
	paceMu     sync.Mutex
	lastPayout time.Time

	// Velocity circuit breaker
	cbMu            sync.Mutex
	cbOpenUntil     int64
	cbReason        string
	cbLastTrippedAt int64
}

func NewEngine(cfg config.Config, st *store.Store) *Engine {
	exempt := NewRangeSet()
	for _, c := range DefaultExemptCIDRs {
		exempt.AddCIDR(c)
	}
	if cfg.ExemptCIDRs != "" {
		for _, c := range strings.Split(cfg.ExemptCIDRs, ",") {
			exempt.AddCIDR(c)
		}
	}
	exempt.Build()

	return &Engine{
		Cfg:                 cfg,
		Store:               st,
		HTTP:                &http.Client{Timeout: 20 * time.Second},
		DNS:                 defaultTXTResolver{},
		Now:                 time.Now,
		RezmossBaseURL:      DefaultRezmossBaseURL,
		RezmossList:         RezmossProviders,
		X4BNetBaseURL:       DefaultX4BNetBaseURL,
		IPAPIBatchURL:       DefaultIPAPIBatchURL,
		PX11BaseURL:         DefaultPX11BaseURL,
		MinRezmossFileRatio: DefaultMinFetchRatio,
		MinRezmossCIDRs:     DefaultMinCIDRs,
		MinX4BFileRatio:     DefaultMinFetchRatio,
		MinX4BCIDRs:         DefaultMinCIDRs,
		exemptSet:           exempt,
		rezmossStatus:       SourceStatus{Name: "rezmoss", MaxAgeSec: rezmossMaxAgeSec},
		x4bStatus:           SourceStatus{Name: "x4bnet", MaxAgeSec: x4bnetMaxAgeSec},
		px11Status:          SourceStatus{Name: "px11", MaxAgeSec: px11MaxAgeSec},
	}
}

// IsExempt reports whether addr is inside a hardcoded or configured exempt CIDR.
func (e *Engine) IsExempt(addr netip.Addr) bool {
	return e.exemptSet.Contains(addr)
}

// IsReadyForPayouts reports whether the anti-bot CIDR lists are loaded and fresh
// enough to accept payouts. While TierCIDR is enforced and either rezmoss or
// X4BNet is empty or stale beyond its MaxAgeSec, payouts must return 503 while
// the site and /healthz remain available.
func (e *Engine) IsReadyForPayouts(now int64) (bool, string) {
	if e.Cfg.TierCIDR != config.TierEnforce {
		return true, ""
	}
	e.mu.RLock()
	rez := e.rezmossStatus
	x4b := e.x4bStatus
	e.mu.RUnlock()

	if rez.LastOK == 0 || x4b.LastOK == 0 {
		return false, "CIDR intelligence lists are still loading"
	}
	if now-rez.LastOK > rez.MaxAgeSec {
		return false, "rezmoss CIDR list is stale"
	}
	if now-x4b.LastOK > x4b.MaxAgeSec {
		return false, "x4bnet CIDR list is stale"
	}
	return true, ""
}

// StartBackgroundRefresh runs an initial bounded-timeout refresh and schedules
// daily (rezmoss, X4BNet) and 25-day (PX11) refreshes until ctx is cancelled.
// If the initial refresh fails, it retries every 60s until lists are loaded.
func (e *Engine) StartBackgroundRefresh(ctx context.Context) {
	if e.Cfg.IntelDisableRefresh {
		return
	}
	go func() {
		timeout := time.Duration(e.Cfg.StartupReadinessTimeoutSec) * time.Second
		if timeout <= 0 {
			timeout = 30 * time.Second
		}
		initCtx, cancel := context.WithTimeout(ctx, timeout)
		e.RefreshAll(initCtx)
		cancel()

		retryTicker := time.NewTicker(60 * time.Second)
		dailyTicker := time.NewTicker(rezmossRefreshInterval)
		px11Ticker := time.NewTicker(px11RefreshInterval)
		defer retryTicker.Stop()
		defer dailyTicker.Stop()
		defer px11Ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-retryTicker.C:
				if ready, _ := e.IsReadyForPayouts(e.Now().Unix()); !ready {
					_ = e.RefreshRezmoss(ctx)
					_ = e.RefreshX4BNet(ctx)
				}
			case <-dailyTicker.C:
				_ = e.RefreshRezmoss(ctx)
				_ = e.RefreshX4BNet(ctx)
			case <-px11Ticker.C:
				if e.Cfg.PX11Token != "" {
					_ = e.RefreshPX11(ctx)
				}
			}
		}
	}()
}

// RefreshAll refreshes rezmoss, X4BNet, and (if configured) PX11.
func (e *Engine) RefreshAll(ctx context.Context) {
	if err := e.RefreshRezmoss(ctx); err != nil {
		log.Printf("antibot: rezmoss refresh failed (keeping last-good): %v", err)
	}
	if err := e.RefreshX4BNet(ctx); err != nil {
		log.Printf("antibot: x4bnet refresh failed (keeping last-good): %v", err)
	}
	if e.Cfg.PX11Token != "" {
		if err := e.RefreshPX11(ctx); err != nil {
			log.Printf("antibot: px11 refresh failed (keeping last-good): %v", err)
		}
	}
}

// RefreshRezmoss downloads & merges rezmoss CIDRs. Only swaps in the new CIDR set
// if >= MinRezmossFileRatio (default 60%) of files fetched AND >= MinRezmossCIDRs
// (default 5000) collapsed ranges were parsed; otherwise keeps last-good and
// surfaces stale state.
func (e *Engine) RefreshRezmoss(ctx context.Context) error {
	now := e.Now().Unix()
	rs, fetchedFiles, totalFiles, firstErr := FetchRezmoss(ctx, e.HTTP, e.RezmossBaseURL, e.RezmossList)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.rezmossStatus.LastAttempt = now

	if totalFiles == 0 {
		err := errors.New("no rezmoss providers configured")
		e.rezmossStatus.LastErr = err.Error()
		return err
	}
	ratio := float64(fetchedFiles) / float64(totalFiles)
	if ratio < e.MinRezmossFileRatio {
		err := fmt.Errorf("rezmoss safety gate: fetched %d/%d files (%.0f%% < %.0f%%): %v",
			fetchedFiles, totalFiles, ratio*100, e.MinRezmossFileRatio*100, firstErr)
		e.rezmossStatus.LastErr = err.Error()
		return err
	}
	if rs.Len() < e.MinRezmossCIDRs {
		err := fmt.Errorf("rezmoss safety gate: collapsed CIDRs %d < %d minimum", rs.Len(), e.MinRezmossCIDRs)
		e.rezmossStatus.LastErr = err.Error()
		return err
	}

	e.rezmossSet = rs
	e.rezmossStatus.LastOK = now
	e.rezmossStatus.LastErr = ""
	e.rezmossStatus.Entries = rs.Len()
	log.Printf("antibot: rezmoss loaded %d collapsed CIDRs (%d/%d files)", rs.Len(), fetchedFiles, totalFiles)
	return nil
}

// RefreshX4BNet downloads X4BNet CIDRs and ASN lists. Only swaps in the new CIDR
// set if >= MinX4BFileRatio (default 60%) of CIDR files fetched AND >= MinX4BCIDRs
// (default 5000) collapsed ranges were parsed — never swaps an empty CIDR set
// just because ASN lists succeeded.
func (e *Engine) RefreshX4BNet(ctx context.Context) error {
	now := e.Now().Unix()
	rs, cidrOK, cidrTotal, asns, firstErr := FetchX4BNet(ctx, e.HTTP, e.X4BNetBaseURL)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.x4bStatus.LastAttempt = now

	ratio := 0.0
	if cidrTotal > 0 {
		ratio = float64(cidrOK) / float64(cidrTotal)
	}
	if ratio < e.MinX4BFileRatio {
		err := fmt.Errorf("x4bnet safety gate: fetched %d/%d CIDR files (%.0f%% < %.0f%%): %v",
			cidrOK, cidrTotal, ratio*100, e.MinX4BFileRatio*100, firstErr)
		e.x4bStatus.LastErr = err.Error()
		return err
	}
	if rs.Len() < e.MinX4BCIDRs {
		err := fmt.Errorf("x4bnet safety gate: collapsed CIDRs %d < %d minimum", rs.Len(), e.MinX4BCIDRs)
		e.x4bStatus.LastErr = err.Error()
		return err
	}

	e.x4bCIDRSet = rs
	if len(asns) > 0 {
		e.x4bASNs = asns
	}
	e.x4bStatus.LastOK = now
	e.x4bStatus.LastErr = ""
	e.x4bStatus.Entries = rs.Len() + len(e.x4bASNs)
	log.Printf("antibot: x4bnet loaded %d collapsed CIDRs (%d/%d files), %d ASNs", rs.Len(), cidrOK, cidrTotal, len(e.x4bASNs))
	return nil
}

// RefreshPX11 downloads IP2Proxy PX11 LITE using PX11_TOKEN. Keeps last-good on failure.
func (e *Engine) RefreshPX11(ctx context.Context) error {
	now := e.Now().Unix()
	ps, err := FetchPX11(ctx, e.HTTP, e.PX11BaseURL, e.Cfg.PX11Token)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.px11Status.LastAttempt = now
	if err != nil {
		e.px11Status.LastErr = err.Error()
		return err
	}
	e.px11Set = ps
	e.px11Status.LastOK = now
	e.px11Status.LastErr = ""
	e.px11Status.Entries = ps.Len()
	log.Printf("antibot: px11 loaded %d proxy ranges", ps.Len())
	return nil
}

// SetTestData allows tests to inject prebuilt RangeSets/ASNs directly.
func (e *Engine) SetTestData(rezmoss, x4bCIDR *RangeSet, x4bASNs map[uint32]string, px11 *ProxyRangeSet) {
	now := e.Now().Unix()
	e.mu.Lock()
	defer e.mu.Unlock()
	if rezmoss != nil {
		e.rezmossSet = rezmoss
		e.rezmossStatus.LastOK = now
		e.rezmossStatus.Entries = rezmoss.Len()
	}
	if x4bCIDR != nil {
		e.x4bCIDRSet = x4bCIDR
		e.x4bStatus.LastOK = now
		e.x4bStatus.Entries = x4bCIDR.Len() + len(x4bASNs)
	}
	if x4bASNs != nil {
		e.x4bASNs = x4bASNs
		e.x4bStatus.LastOK = now
		e.x4bStatus.Entries = e.x4bCIDRSet.Len() + len(x4bASNs)
	}
	if px11 != nil {
		e.px11Set = px11
		e.px11Status.LastOK = now
		e.px11Status.Entries = px11.Len()
	}
}

// SetTestTimestamps lets tests simulate stale or unloaded CIDR timestamps.
func (e *Engine) SetTestTimestamps(rezmossLastOK, x4bLastOK int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.rezmossStatus.LastOK = rezmossLastOK
	e.x4bStatus.LastOK = x4bLastOK
}

func (e *Engine) rezmossContains(addr netip.Addr) bool {
	e.mu.RLock()
	rs := e.rezmossSet
	e.mu.RUnlock()
	return rs.Contains(addr)
}

func (e *Engine) x4bCIDRContains(addr netip.Addr) bool {
	e.mu.RLock()
	rs := e.x4bCIDRSet
	e.mu.RUnlock()
	return rs.Contains(addr)
}

func (e *Engine) x4bASNBanned(asn uint32) (string, bool) {
	e.mu.RLock()
	m := e.x4bASNs
	e.mu.RUnlock()
	if m == nil {
		return "", false
	}
	r, ok := m[asn]
	return r, ok
}

func (e *Engine) px11Lookup(addr netip.Addr) (string, bool) {
	e.mu.RLock()
	ps := e.px11Set
	e.mu.RUnlock()
	return ps.Lookup(addr)
}

func (e *Engine) lookupIPIntel(ctx context.Context, ip string, addr netip.Addr, now int64) store.IPIntel {
	if cached, ok := e.Store.GetIPIntel(ctx, ip, now, ipIntelTTLSec); ok {
		return cached
	}
	resMap, err := LookupIPAPIBatch(ctx, e.HTTP, e.IPAPIBatchURL, []string{ip}, now)
	if err == nil {
		if intel, ok := resMap[ip]; ok {
			e.Store.SetIPIntel(ctx, intel)
			if intel.ASN > 0 {
				e.Store.UpsertASNIntel(ctx, store.ASNIntel{
					ASN:       intel.ASN,
					ASName:    intel.ASName,
					UpdatedAt: now,
				})
			}
			return intel
		}
	}
	// Fallback: resolve origin ASN via Team Cymru DNS (no bgp.he.net scraping).
	var out store.IPIntel
	out.IP = ip
	if valid := addr.IsValid(); valid {
		if asn, ok := LookupCymruOriginASN(ctx, e.DNS, addr); ok {
			out.ASN = asn
		}
	}
	return out
}

func (e *Engine) lookupCymruASN(ctx context.Context, asn uint32, now int64) (int, string) {
	if cached, ok := e.Store.GetASNIntel(ctx, asn); ok && cached.CymruCheckedAt > 0 && now-cached.CymruCheckedAt < cymruTTLSec {
		return cached.AllocYear, cached.ASName
	}
	year, name, ok := LookupCymruASN(ctx, e.DNS, asn)
	if !ok {
		return 0, ""
	}
	e.Store.UpsertASNIntel(ctx, store.ASNIntel{
		ASN:            asn,
		ASName:         name,
		AllocYear:      year,
		CymruCheckedAt: now,
		UpdatedAt:      now,
	})
	return year, name
}

// --- Volume Auto-Ban (>100 /api/* hits in 6h) ---

// RecordAPIHit tracks /api/* request volume per IP (/32) or IPv6 /64.
// Returns true if the request should be blocked due to volume auto-ban.
func (e *Engine) RecordAPIHit(ctx context.Context, ip string, now int64) (blocked bool) {
	if e.Cfg.TierVolume == config.TierOff || e.Cfg.VolumeMaxHits6h <= 0 {
		return false
	}
	if netutil.IsPrivateIP(ip) {
		return false
	}
	if addr, ok := netutil.ParseNormalizedAddr(ip); ok && e.IsExempt(addr) {
		return false
	}
	ipKey := netutil.SubnetKey(ip)
	if ab, active := e.Store.ActiveAutoBan(ctx, "ip", ipKey, now); active && ab.Source == "volume" {
		if e.Cfg.TierVolume == config.TierShadow {
			return false
		}
		return true
	}

	hits, err := e.Store.IncrementAPIHit(ctx, ipKey, now)
	if err != nil || hits <= e.Cfg.VolumeMaxHits6h {
		return false
	}

	reason := fmt.Sprintf("volume:%d_hits_6h", hits)
	if e.Cfg.TierVolume == config.TierShadow {
		e.Store.RecordAntibotEvent(ctx, store.AntibotEvent{
			CreatedAt: now, IP: ip, IPKey: ipKey, Tier: "volume", Action: "would_block", Reason: reason,
		})
		return false
	}
	e.Store.UpsertAutoBan(ctx, "ip", ipKey, reason, "volume", now, autoBanVolumeTTLSec)
	e.Store.RecordAntibotEvent(ctx, store.AntibotEvent{
		CreatedAt: now, IP: ip, IPKey: ipKey, Tier: "volume", Action: "deny", Reason: reason,
	})
	return true
}

// --- Payout Queue Rate-Limiter ---

// WaitPayoutSlot paces outgoing gateway payouts by PayoutMinIntervalMs.
func (e *Engine) WaitPayoutSlot(ctx context.Context) error {
	interval := time.Duration(e.Cfg.PayoutMinIntervalMs) * time.Millisecond
	if interval <= 0 {
		return nil
	}
	e.paceMu.Lock()
	now := e.Now()
	wait := e.lastPayout.Add(interval).Sub(now)
	if wait > 0 {
		e.lastPayout = e.lastPayout.Add(interval)
	} else {
		e.lastPayout = now
		wait = 0
	}
	e.paceMu.Unlock()

	if wait <= 0 {
		return nil
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// --- Velocity Circuit Breaker + Optional ALERT_WEBHOOK_URL ---

func (e *Engine) IsCircuitBreakerOpen(now int64) (bool, string) {
	e.cbMu.Lock()
	defer e.cbMu.Unlock()
	if e.cbOpenUntil > now {
		return true, e.cbReason
	}
	return false, ""
}

// CheckVelocityBreaker inspects trailing 10-minute successful payouts and trips
// the circuit breaker + fires ALERT_WEBHOOK_URL if velocity exceeds the limit.
func (e *Engine) CheckVelocityBreaker(ctx context.Context, now int64) bool {
	if e.Cfg.CircuitBreakerMax10m <= 0 {
		return false
	}
	if open, _ := e.IsCircuitBreakerOpen(now); open {
		return true
	}
	count, err := e.Store.SuccessfulClaimsSince(ctx, now-600)
	if err != nil || count < e.Cfg.CircuitBreakerMax10m {
		return false
	}

	reason := fmt.Sprintf("payout_velocity:%d_in_10m", count)
	e.cbMu.Lock()
	e.cbOpenUntil = now + int64(e.Cfg.CircuitBreakerCoolSec)
	e.cbReason = reason
	e.cbLastTrippedAt = now
	e.cbMu.Unlock()

	e.Store.RecordAntibotEvent(ctx, store.AntibotEvent{
		CreatedAt: now, IP: "system", IPKey: "system", Tier: "circuit_breaker",
		Action: "circuit_breaker", Reason: reason,
	})
	e.fireAlertWebhook(reason, count)
	return true
}

func (e *Engine) ResetCircuitBreaker() {
	e.cbMu.Lock()
	e.cbOpenUntil = 0
	e.cbReason = ""
	e.cbMu.Unlock()
}

func (e *Engine) fireAlertWebhook(reason string, count int) {
	if e.Cfg.AlertWebhookURL == "" {
		return
	}
	go func() {
		msg := fmt.Sprintf("[BNT Faucet] Circuit breaker tripped: %s (payouts_10m=%d)", reason, count)
		payload, _ := json.Marshal(map[string]any{
			"content": msg,
			"text":    msg,
			"reason":  reason,
			"count":   count,
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.Cfg.AlertWebhookURL, bytes.NewReader(payload))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := e.HTTP.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
}

// --- Single-Use HMAC Claim Ticket + Turnstile cdata Binding ---

// MintClaimTicket issues a signed single-use ticket bound to ipKey and issuedAt,
// plus the matching Turnstile cdata token bound to (ipKey, session, ticketNonce).
func (e *Engine) MintClaimTicket(ipKey, session string, now int64) (ticket string, cdata string, err error) {
	var nonceBytes [12]byte
	if _, err = rand.Read(nonceBytes[:]); err != nil {
		return "", "", err
	}
	nonce := hex.EncodeToString(nonceBytes[:])
	payload := fmt.Sprintf("%s|%d|%s", ipKey, now, nonce)
	mac := e.ticketMAC(payload)
	raw := payload + "|" + mac
	ticket = base64.RawURLEncoding.EncodeToString([]byte(raw))
	cdata = gateway.ComputeTurnstileCdata(ipKey, session, nonce)
	return ticket, cdata, nil
}

// ExtractTicketNonce verifies the ticket HMAC and IP binding without consuming
// the nonce, returning the nonce for Turnstile cdata binding.
func (e *Engine) ExtractTicketNonce(ticket, ipKey string) (string, bool) {
	if strings.TrimSpace(ticket) == "" {
		return "", false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(ticket))
	if err != nil {
		return "", false
	}
	parts := strings.Split(string(decoded), "|")
	if len(parts) != 4 {
		return "", false
	}
	tIPKey, tIssuedStr, nonce, sig := parts[0], parts[1], parts[2], parts[3]
	if tIPKey != ipKey {
		return "", false
	}
	expected := e.ticketMAC(tIPKey + "|" + tIssuedStr + "|" + nonce)
	if !hmac.Equal([]byte(sig), []byte(expected)) {
		return "", false
	}
	return nonce, true
}

// VerifyClaimTicket validates signature, IP binding, min/max age, and single-use nonce.
func (e *Engine) VerifyClaimTicket(ctx context.Context, ticket, ipKey string, now int64) error {
	if strings.TrimSpace(ticket) == "" {
		return errors.New("missing")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(ticket))
	if err != nil {
		return errors.New("malformed")
	}
	parts := strings.Split(string(decoded), "|")
	if len(parts) != 4 {
		return errors.New("malformed")
	}
	tIPKey, tIssuedStr, nonce, sig := parts[0], parts[1], parts[2], parts[3]
	if tIPKey != ipKey {
		return errors.New("ip_mismatch")
	}
	expected := e.ticketMAC(tIPKey + "|" + tIssuedStr + "|" + nonce)
	if !hmac.Equal([]byte(sig), []byte(expected)) {
		return errors.New("bad_sig")
	}
	issuedAt, err := strconv.ParseInt(tIssuedStr, 10, 64)
	if err != nil {
		return errors.New("bad_ts")
	}
	age := now - issuedAt
	if age < int64(e.Cfg.TicketMinAgeSec) {
		return errors.New("too_fast")
	}
	if age > ticketMaxAgeSec {
		return errors.New("expired")
	}
	if !e.Store.ConsumeTicketNonce(ctx, nonce, issuedAt+ticketMaxAgeSec) {
		return errors.New("replayed")
	}
	return nil
}

func (e *Engine) ticketMAC(payload string) string {
	mac := hmac.New(sha256.New, []byte(e.Cfg.TicketSecret))
	_, _ = mac.Write([]byte(payload))
	return hex.EncodeToString(mac.Sum(nil))[:32]
}

// --- Health & Admin Visibility ---

type HealthReport struct {
	ReadyForPayouts      bool                    `json:"readyForPayouts"`
	NotReadyReason       string                  `json:"notReadyReason,omitempty"`
	CircuitBreakerOpen   bool                    `json:"circuitBreakerOpen"`
	CircuitBreakerReason string                  `json:"circuitBreakerReason,omitempty"`
	AnyStale             bool                    `json:"anyStale"`
	Sources              map[string]SourceStatus `json:"sources"`
	Tiers                map[string]string       `json:"tiers"`
}

func (e *Engine) HealthStatus(ctx context.Context) HealthReport {
	now := e.Now().Unix()
	e.mu.RLock()
	rez := e.rezmossStatus
	x4b := e.x4bStatus
	px11 := e.px11Status
	e.mu.RUnlock()

	rez.Stale = rez.LastOK == 0 || (now-rez.LastOK > rez.MaxAgeSec)
	x4b.Stale = x4b.LastOK == 0 || (now-x4b.LastOK > x4b.MaxAgeSec)
	if e.Cfg.PX11Token != "" {
		px11.Stale = px11.LastOK == 0 || (now-px11.LastOK > px11.MaxAgeSec)
	} else {
		px11.Stale = false
	}

	open, reason := e.IsCircuitBreakerOpen(now)
	ready, notReadyReason := e.IsReadyForPayouts(now)
	anyStale := (e.Cfg.TierCIDR != config.TierOff && (rez.Stale || x4b.Stale)) || (e.Cfg.PX11Token != "" && px11.Stale)

	return HealthReport{
		ReadyForPayouts:      ready,
		NotReadyReason:       notReadyReason,
		CircuitBreakerOpen:   open,
		CircuitBreakerReason: reason,
		AnyStale:             anyStale,
		Sources: map[string]SourceStatus{
			"rezmoss": rez,
			"x4bnet":  x4b,
			"px11":    px11,
		},
		Tiers: map[string]string{
			"cidr":      string(e.Cfg.TierCIDR),
			"asn":       string(e.Cfg.TierASN),
			"px11":      string(e.Cfg.TierPX11),
			"volume":    string(e.Cfg.TierVolume),
			"velocity":  string(e.Cfg.TierVelocity),
			"probation": string(e.Cfg.TierProbation),
			"ticket":    string(e.Cfg.TierTicket),
		},
	}
}
