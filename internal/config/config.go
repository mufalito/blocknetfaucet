package config

import (
	"bufio"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/mufalito/blocknetfaucet/internal/bnt"
	"github.com/mufalito/blocknetfaucet/internal/netutil"
)

// TierMode controls how an anti-bot tier behaves: "off", "shadow" (log only), or "enforce".
type TierMode string

const (
	TierOff     TierMode = "off"
	TierShadow  TierMode = "shadow"
	TierEnforce TierMode = "enforce"
)

func parseTierMode(raw string, def TierMode) TierMode {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "off", "0", "false", "disabled":
		return TierOff
	case "shadow", "dryrun", "log":
		return TierShadow
	case "enforce", "on", "1", "true":
		return TierEnforce
	default:
		return def
	}
}

func parseBool(raw string, def bool) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return def
	}
	return s == "1" || s == "true" || s == "yes" || s == "on"
}

func parseInt(raw string, def int) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return def
	}
	return n
}

// Config holds validated process-wide configuration loaded from environment
// variables (with optional .env file support).
type Config struct {
	// Core faucet settings (preserving all existing env var names).
	Port              int
	GatewayURL        string // no trailing slash
	PayoutAPIKey      string
	AuthAPIKey        string // "" hides wallet sign-in
	AdminPassword     string
	IPHeader          string         // "" uses socket peer address; only trusted from a trusted-proxy peer
	TrustedProxyCIDRs []netip.Prefix // peers allowed to supply IPHeader (default: loopback + private/Docker bridge ranges)
	TurnstileSitekey  string
	TurnstileSecret   string // "" disables captcha verification
	AmountBNTSeed     string // production default: "0.1"
	DBPath            string
	StaticDir         string
	ClientDistDir     string
	CookieSecure      bool

	// Anti-bot intelligence credentials & refresh
	PX11Token                  string // IP2Proxy PX11 LITE download token (blank disables PX11)
	IntelDisableRefresh        bool   // disable background network refreshes (tests/offline)
	ExemptCIDRs                string // optional extra comma-separated exempt CIDRs
	StartupReadinessTimeoutSec int    // bounded wait for initial CIDR refresh on boot (default 30s)

	// Per-tier anti-bot modes: off | shadow | enforce
	TierCIDR      TierMode // rezmoss + X4BNet CIDRs (default: enforce)
	TierASN       TierMode // X4BNet ASNs, ip-api hosting/proxy, Cymru >=2019, hosting keywords (default: enforce)
	TierPX11      TierMode // IP2Proxy PX11 LITE (default: enforce when PX11_TOKEN set)
	TierVolume    TierMode // >100 /api/* hits in 6h auto-ban (default: enforce)
	TierVelocity  TierMode // /24 and ASN distinct-address velocity (default: enforce)
	TierProbation TierMode // first-seen IP/address/ASN probation delay + re-verdict (default: shadow)
	TierTicket    TierMode // single-use claim ticket after page load (default: shadow)

	// Stealth-address & Turnstile hardening
	RequireSignedClaim bool   // default false; when true, keys limits to authenticated wallet identity
	TurnstileBindCdata bool   // default false; when true, checks Turnstile action + cdata binding
	TicketSecret       string // HMAC key for claim tickets (auto-derived from AdminPassword if blank)
	TicketMinAgeSec    int    // minimum seconds between ticket mint and drip (default 2)

	// Caps, rate limiting, probation & circuit breaker
	HourlyCapBNTSeed      string // default "5"
	PayoutMinIntervalMs   int    // payout queue pacing (default 1000ms)
	CircuitBreakerMax10m  int    // max successful payouts in 10m before tripping (default 20)
	CircuitBreakerCoolSec int    // circuit breaker open duration in seconds (default 900)
	AlertWebhookURL       string // optional webhook for circuit breaker / anomaly alerts
	VolumeMaxHits6h       int    // default 100
	Slash24MaxAddrs24h    int    // distinct addresses per IPv4 /24 in 24h (default 5)
	ASNMaxAddrs24h        int    // distinct addresses per non-ISP ASN in 24h (default 15)
	ProbationDelayMs      int    // probation delay before re-verdict (default 3000ms)
	RiskDenyThreshold     int    // soft risk score >= this denies (default 80)
	RiskProbThreshold     int    // soft risk score >= this triggers probation (default 40)
	TrustedMinClaims      int    // clean claims for signed-in wallet earned trust (default 3)
}

// LoadDotEnv loads key=value pairs from path if it exists, without overwriting
// variables already set in the process environment.
func LoadDotEnv(path string) error {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		idx := strings.IndexByte(line, '=')
		if idx <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:idx])
		val := strings.TrimSpace(line[idx+1:])
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		if _, exists := os.LookupEnv(key); !exists {
			_ = os.Setenv(key, val)
		}
	}
	return sc.Err()
}

// Load reads and validates configuration from the environment (after loading .env
// from the current working directory if present).
func Load() (Config, error) {
	_ = LoadDotEnv(".env")
	return LoadFromLookup(os.Getenv)
}

// LoadFromLookup validates config using a custom lookup function (for testing).
func LoadFromLookup(getenv func(string) string) (Config, error) {
	gatewayURL := strings.TrimRight(strings.TrimSpace(getenv("GATEWAY_URL")), "/")
	payoutAPIKey := strings.TrimSpace(getenv("PAYOUT_API_KEY"))
	adminPassword := strings.TrimSpace(getenv("ADMIN_PASSWORD"))
	amountSeed := strings.TrimSpace(getenv("AMOUNT_BNT"))
	if amountSeed == "" {
		amountSeed = "0.1"
	}

	if gatewayURL == "" {
		return Config{}, errors.New(".env: GATEWAY_URL is blank — set it before running")
	}
	if payoutAPIKey == "" {
		return Config{}, errors.New(".env: PAYOUT_API_KEY is blank — set it before running")
	}
	if adminPassword == "" {
		return Config{}, errors.New(".env: ADMIN_PASSWORD is blank — set it before running")
	}
	if _, ok := bnt.ParseAtomic(amountSeed); !ok {
		return Config{}, fmt.Errorf(".env: cannot parse AMOUNT_BNT '%s' as a positive BNT amount", amountSeed)
	}

	hourlyCapSeed := strings.TrimSpace(getenv("HOURLY_CAP_BNT"))
	if hourlyCapSeed == "" {
		hourlyCapSeed = "5"
	}
	if _, ok := bnt.ParseAtomic(hourlyCapSeed); !ok {
		return Config{}, fmt.Errorf(".env: cannot parse HOURLY_CAP_BNT '%s' as a positive BNT amount", hourlyCapSeed)
	}

	portStr := strings.TrimSpace(getenv("PORT"))
	if portStr == "" {
		portStr = "8097"
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return Config{}, fmt.Errorf(".env: PORT must be an integer 1-65535, got '%s'", portStr)
	}

	dbPath := strings.TrimSpace(getenv("DB_PATH"))
	if dbPath == "" {
		dbPath = "faucet.db"
	}
	staticDir := strings.TrimSpace(getenv("STATIC_DIR"))
	if staticDir == "" {
		staticDir = "static"
	}
	clientDistDir := strings.TrimSpace(getenv("CLIENT_DIST_DIR"))
	if clientDistDir == "" {
		clientDistDir = filepath.Join("dist", "client")
	}

	ticketSecret := strings.TrimSpace(getenv("TICKET_SECRET"))
	if ticketSecret == "" {
		ticketSecret = adminPassword
	}

	trustedProxies, err := netutil.ParseTrustedProxyCIDRs(getenv("TRUSTED_PROXY_CIDRS"))
	if err != nil {
		return Config{}, fmt.Errorf(".env: TRUSTED_PROXY_CIDRS: %w", err)
	}

	return Config{
		Port:              port,
		GatewayURL:        gatewayURL,
		PayoutAPIKey:      payoutAPIKey,
		AuthAPIKey:        strings.TrimSpace(getenv("AUTH_API_KEY")),
		AdminPassword:     adminPassword,
		IPHeader:          strings.TrimSpace(getenv("IP_HEADER")),
		TrustedProxyCIDRs: trustedProxies,
		TurnstileSitekey:  strings.TrimSpace(getenv("TURNSTILE_SITEKEY")),
		TurnstileSecret:   strings.TrimSpace(getenv("TURNSTILE_SECRET")),
		AmountBNTSeed:     amountSeed,
		DBPath:            dbPath,
		StaticDir:         staticDir,
		ClientDistDir:     clientDistDir,
		CookieSecure:      parseBool(getenv("COOKIE_SECURE"), false),

		PX11Token:                  strings.TrimSpace(getenv("PX11_TOKEN")),
		IntelDisableRefresh:        parseBool(getenv("INTEL_DISABLE_REFRESH"), false),
		ExemptCIDRs:                strings.TrimSpace(getenv("EXEMPT_CIDRS")),
		StartupReadinessTimeoutSec: parseInt(getenv("STARTUP_READINESS_TIMEOUT_SEC"), 30),

		TierCIDR:      parseTierMode(getenv("ANTIBOT_TIER_CIDR"), TierEnforce),
		TierASN:       parseTierMode(getenv("ANTIBOT_TIER_ASN"), TierEnforce),
		TierPX11:      parseTierMode(getenv("ANTIBOT_TIER_PX11"), TierEnforce),
		TierVolume:    parseTierMode(getenv("ANTIBOT_TIER_VOLUME"), TierEnforce),
		TierVelocity:  parseTierMode(getenv("ANTIBOT_TIER_VELOCITY"), TierEnforce),
		TierProbation: parseTierMode(getenv("ANTIBOT_TIER_PROBATION"), TierShadow),
		TierTicket:    parseTierMode(getenv("ANTIBOT_TIER_TICKET"), TierShadow),

		RequireSignedClaim: parseBool(getenv("REQUIRE_SIGNED_CLAIM"), false),
		TurnstileBindCdata: parseBool(getenv("TURNSTILE_BIND_CDATA"), false),
		TicketSecret:       ticketSecret,
		TicketMinAgeSec:    parseInt(getenv("TICKET_MIN_AGE_SEC"), 2),

		HourlyCapBNTSeed:      hourlyCapSeed,
		PayoutMinIntervalMs:   parseInt(getenv("PAYOUT_MIN_INTERVAL_MS"), 1000),
		CircuitBreakerMax10m:  parseInt(getenv("CIRCUIT_BREAKER_MAX_10M"), 20),
		CircuitBreakerCoolSec: parseInt(getenv("CIRCUIT_BREAKER_COOLDOWN_SEC"), 900),
		AlertWebhookURL:       strings.TrimSpace(getenv("ALERT_WEBHOOK_URL")),
		VolumeMaxHits6h:       parseInt(getenv("VOLUME_MAX_HITS_6H"), 100),
		Slash24MaxAddrs24h:    parseInt(getenv("SLASH24_MAX_ADDRS_24H"), 5),
		ASNMaxAddrs24h:        parseInt(getenv("ASN_MAX_ADDRS_24H"), 15),
		ProbationDelayMs:      parseInt(getenv("PROBATION_DELAY_MS"), 3000),
		RiskDenyThreshold:     parseInt(getenv("RISK_DENY_THRESHOLD"), 80),
		RiskProbThreshold:     parseInt(getenv("RISK_PROBATION_THRESHOLD"), 40),
		TrustedMinClaims:      parseInt(getenv("TRUSTED_MIN_CLAIMS"), 3),
	}, nil
}
