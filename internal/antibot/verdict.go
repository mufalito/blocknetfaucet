package antibot

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/mufalito/blocknetfaucet/internal/config"
	"github.com/mufalito/blocknetfaucet/internal/netutil"
	"github.com/mufalito/blocknetfaucet/internal/store"
)

// DefaultExemptCIDRs are never banned or blocked by anti-bot rules.
var DefaultExemptCIDRs = []string{
	"38.51.244.0/24",
	"2a0d:5940:112:119::/64",
	"89.117.134.123/32",
}

// NeverBanASNs are tier-1 carriers and major corporate networks that must NEVER
// be ASN-banned (a single proxy hit on these ASNs only bans /32 or IPv6 /64).
var NeverBanASNs = map[uint32]struct{}{
	174:   {}, // Cogent
	3356:  {}, // Lumen / Level3
	1299:  {}, // Arelion / Telia
	2914:  {}, // NTT
	3257:  {}, // GTT
	6461:  {}, // Zayo
	6453:  {}, // TATA
	3491:  {}, // PCCW
	6939:  {}, // Hurricane Electric
	701:   {}, // Verizon Business
	7018:  {}, // AT&T
	3320:  {}, // Deutsche Telekom
	5511:  {}, // Orange
	1239:  {}, // Sprint
	714:   {}, // Apple
	15169: {}, // Google
	8075:  {}, // Microsoft
}

// ConsumerISPRegex is the exact production case-insensitive allowlist protecting
// residential and consumer ISP ASNs from ASN-wide bans.
var ConsumerISPRegex = regexp.MustCompile(`(?i)(SoftBank|KDDI|NTT|OCN\b|DOCOMO|docomo|Sony|So-net|Rakuten|JCOM|J:COM|TOKAI\b|ZTV\b|Phoenix Communications|ARTERIA|UCOM\b|VNPT|BIGLOBE|IIJ\b|PLALA|nifty|AsahiNet|Internet Initiative|GIGAINFRA|JTCL|Sony Network|Comcast|Charter|Cox\b|T-Mobile|Verizon|AT&T|ATandT|Frontier|Lumen|Biznet|Telkom|TM TECHNOLOGY|Telekom|Vodafone|China Telecom|China Unicom|Jio|Airtel|Claro|Telefonica|America Movil|Mega Cable|XTRIM|Cable|CATV|Broadband|Fiber|Fibre)`)

// HostingRegex is the exact production case-insensitive hosting/datacenter regex
// applied to AS names and domains (only when not protected by NeverBanASNs or ConsumerISPRegex).
var HostingRegex = regexp.MustCompile(`(?i)(cloud|host|datacenter|data center|vps|colocat|dedicat|servidor)`)

const (
	autoBanNodeTTLSec   int64 = 7 * 86400  // 7 days for single-node /32 or /64 proxy bans
	autoBanASNTTLSec    int64 = 14 * 86400 // 14 days for auto-banned ASNs before re-verdict
	autoBanVolumeTTLSec int64 = 86400      // 24 hours for volume (>100 /api/* in 6h) bans
	ipIntelTTLSec       int64 = 86400      // 24h per-IP ip-api cache
	cymruTTLSec         int64 = 30 * 86400 // 30d per-ASN Team Cymru cache
)

// IsNeverBanASN reports whether asn is in the tier-1/corporate never-ban set.
func IsNeverBanASN(asn uint32) bool {
	_, ok := NeverBanASNs[asn]
	return ok
}

// IsConsumerISPName reports whether an AS name matches the production consumer ISP regex.
func IsConsumerISPName(asName string) bool {
	if strings.TrimSpace(asName) == "" {
		return false
	}
	return ConsumerISPRegex.MatchString(asName)
}

// HasHostingKeyword reports whether an AS name or domain matches the production hosting regex.
func HasHostingKeyword(asName, domain string) bool {
	combined := strings.TrimSpace(asName + " " + domain)
	if combined == "" {
		return false
	}
	return HostingRegex.MatchString(combined)
}

// ClaimContext carries all inputs needed to evaluate a claim against anti-bot tiers.
type ClaimContext struct {
	IP          string
	IPKey       string // IPv4 /32 or IPv6 /64
	Subnet24    string // IPv4 /24 if IPv4
	Address     string
	WalletID    string // authenticated wallet address when signed in
	ClaimTicket string
	Now         int64
}

// Verdict is the outcome of Engine.Evaluate.
type Verdict struct {
	Allowed     bool
	HTTPStatus  int
	PublicError string
	Tier        string
	Reason      string
	ASN         uint32
	CountryCode string
	RiskScore   int
	Probation   bool
	ShadowHits  []string
	Exempt      bool
	Trusted     bool
}

// Evaluate runs the full anti-bot verdict pipeline in strict precedence order:
//  1. Hard exemptions (38.51.244.0/24, 2a0d:5940:112:119::/64, 89.117.134.123/32, private IPs)
//  2. Active TTL auto-bans (re-verdict automatically once expired)
//  3. Collapsed CIDR lists (rezmoss 33 providers + X4BNet VPN/datacenter)
//  4. IP2Proxy PX11 LITE (PUB/TOR/WEB/RES -> node-only /32 or /64 ban; VPN/DCH -> ASN ban)
//  5. IP/ASN intelligence (ip-api.com/batch + Team Cymru DNS >=2019 + X4BNet ASN + hosting regex)
//     respecting NeverBanASNs and ConsumerISPRegex (downgrading proxy hits to node-only ban)
//  6. Identity-graph velocity (/24 and ASN distinct-address velocity)
//  7. Single-use claim ticket verification
//  8. Soft risk score + earned trust bonus + probation delay/re-verdict
func (e *Engine) Evaluate(ctx context.Context, cc ClaimContext) Verdict {
	addr, validIP := netutil.ParseNormalizedAddr(cc.IP)

	// 1. Hard exemptions first (never banned or blocked by anti-bot rules).
	if validIP && e.IsExempt(addr) {
		return Verdict{Allowed: true, Exempt: true, CountryCode: "EX"}
	}
	if netutil.IsPrivateIP(cc.IP) {
		return Verdict{Allowed: true, Exempt: true, CountryCode: "PR"}
	}

	v := Verdict{Allowed: true, CountryCode: "XX"}

	// Helper to handle a tier hit according to its mode (off | shadow | enforce).
	handleHit := func(mode config.TierMode, tier, reason, publicErr string, httpStatus int) (blocked bool) {
		if mode == config.TierOff {
			return false
		}
		if mode == config.TierShadow {
			v.ShadowHits = append(v.ShadowHits, tier+":"+reason)
			e.Store.RecordAntibotEvent(ctx, store.AntibotEvent{
				CreatedAt: cc.Now, IP: cc.IP, IPKey: cc.IPKey, Address: cc.Address,
				ASN: v.ASN, Tier: tier, Action: "would_block", Reason: reason, RiskScore: v.RiskScore,
			})
			return false
		}
		e.Store.RecordAntibotEvent(ctx, store.AntibotEvent{
			CreatedAt: cc.Now, IP: cc.IP, IPKey: cc.IPKey, Address: cc.Address,
			ASN: v.ASN, Tier: tier, Action: "deny", Reason: reason, RiskScore: v.RiskScore,
		})
		v.Allowed = false
		v.HTTPStatus = httpStatus
		v.PublicError = publicErr
		v.Tier = tier
		v.Reason = reason
		return true
	}

	// 2. Active TTL auto-ban check (node /32 or IPv6 /64, volume or proxy node).
	if ab, active := e.Store.ActiveAutoBan(ctx, "ip", cc.IPKey, cc.Now); active {
		mode := e.Cfg.TierASN
		if ab.Source == "volume" {
			mode = e.Cfg.TierVolume
		} else if strings.HasPrefix(ab.Source, "px11") {
			mode = e.Cfg.TierPX11
		}
		if handleHit(mode, ab.Source, "autoban:"+ab.Reason, "Automated traffic or proxy detected.", 403) {
			return v
		}
	}

	// 3. Collapsed CIDR lists: rezmoss (33 cloud/VPN providers) + X4BNet.
	if validIP && e.Cfg.TierCIDR != config.TierOff {
		if e.rezmossContains(addr) {
			if handleHit(e.Cfg.TierCIDR, "cidr", "rezmoss:cloud-provider", "Datacenter, cloud, or VPN IPs are not allowed.", 403) {
				return v
			}
		}
		if e.x4bCIDRContains(addr) {
			if handleHit(e.Cfg.TierCIDR, "cidr", "x4bnet:cidr", "Datacenter, cloud, or VPN IPs are not allowed.", 403) {
				return v
			}
		}
	}

	// 4. Resolve IP intelligence (ip-api.com/batch with 24h SQLite cache + Cymru origin fallback).
	ipIntel := e.lookupIPIntel(ctx, cc.IP, addr, cc.Now)
	if ipIntel.CountryCode != "" {
		v.CountryCode = ipIntel.CountryCode
	}
	v.ASN = ipIntel.ASN

	// Check protected ASN status (tier-1/corporate never-ban list OR consumer ISP regex).
	asName := ipIntel.ASName
	var cymruYear int
	var cymruName string
	if v.ASN > 0 {
		cymruYear, cymruName = e.lookupCymruASN(ctx, v.ASN, cc.Now)
		if asName == "" {
			asName = cymruName
		}
	}
	protectedASN := IsNeverBanASN(v.ASN) || IsConsumerISPName(asName) || IsConsumerISPName(cymruName)

	// 5. IP2Proxy PX11 LITE check.
	if validIP && e.Cfg.TierPX11 != config.TierOff {
		if proxyType, hit := e.px11Lookup(addr); hit {
			switch proxyType {
			case "PUB", "TOR", "WEB", "RES":
				// Node-only ban (/32 or IPv6 /64), NEVER ban the ASN.
				if e.Cfg.TierPX11 == config.TierEnforce {
					e.Store.UpsertAutoBan(ctx, "ip", cc.IPKey, "px11:"+proxyType, "px11", cc.Now, autoBanNodeTTLSec)
				}
				if handleHit(e.Cfg.TierPX11, "px11", "px11_node:"+proxyType, "Proxy or anonymizer exit nodes are not allowed.", 403) {
					return v
				}
			case "VPN", "DCH":
				if protectedASN || v.ASN == 0 {
					// Single proxy node on protected/consumer ASN -> node-only ban.
					if e.Cfg.TierPX11 == config.TierEnforce {
						e.Store.UpsertAutoBan(ctx, "ip", cc.IPKey, "px11_node:"+proxyType, "px11", cc.Now, autoBanNodeTTLSec)
					}
				} else if e.Cfg.TierPX11 == config.TierEnforce {
					e.Store.UpsertBannedASN(ctx, v.ASN, "px11:"+proxyType, "px11", cc.Now, autoBanASNTTLSec)
				}
				if handleHit(e.Cfg.TierPX11, "px11", "px11:"+proxyType, "VPN or datacenter networks are not allowed.", 403) {
					return v
				}
			}
		}
	}

	// 6. ASN checks (X4BNet ASN list, DB banned_asns, hosting regex, ip-api hosting/proxy, Cymru >= 2019).
	if e.Cfg.TierASN != config.TierOff {
		// 6a. Check X4BNet ASN list (respecting never-ban/consumer protection).
		if !protectedASN && v.ASN > 0 {
			if reason, banned := e.x4bASNBanned(v.ASN); banned {
				if handleHit(e.Cfg.TierASN, "asn", reason, "VPN or datacenter networks are not allowed.", 403) {
					return v
				}
			}
			// 6b. Persisted banned_asns table (replaces bgp.he.net prefix scraping).
			if ba, banned := e.Store.IsASNBanned(ctx, v.ASN, cc.Now); banned {
				if handleHit(e.Cfg.TierASN, "asn", "banned_asn:"+ba.Reason, "VPN or datacenter networks are not allowed.", 403) {
					return v
				}
			}
		}

		// 6c. Hosting regex in AS name/domain (only if not protected consumer ISP / tier-1).
		if !protectedASN && HasHostingKeyword(asName, ipIntel.Domain) {
			if v.ASN > 0 && e.Cfg.TierASN == config.TierEnforce {
				e.Store.UpsertBannedASN(ctx, v.ASN, "hosting_keyword:"+asName, "asn_keyword", cc.Now, autoBanASNTTLSec)
			}
			if handleHit(e.Cfg.TierASN, "asn", "hosting_keyword", "Datacenter or hosting networks are not allowed.", 403) {
				return v
			}
		}

		// 6d. ip-api hosting / proxy flags.
		if ipIntel.Hosting || ipIntel.Proxy {
			reason := "ipapi:hosting"
			if ipIntel.Proxy {
				reason = "ipapi:proxy"
			}
			if protectedASN || (cymruYear > 0 && cymruYear < 2019 && ipIntel.Proxy && !ipIntel.Hosting) {
				// Single proxy node on an old consumer/protected ASN -> ban only /32 or /64, NOT the ASN.
				if e.Cfg.TierASN == config.TierEnforce {
					e.Store.UpsertAutoBan(ctx, "ip", cc.IPKey, reason+"_node", "ipapi_node", cc.Now, autoBanNodeTTLSec)
				}
			} else if v.ASN > 0 && e.Cfg.TierASN == config.TierEnforce {
				e.Store.UpsertBannedASN(ctx, v.ASN, reason, "ipapi", cc.Now, autoBanASNTTLSec)
			}
			if handleHit(e.Cfg.TierASN, "asn", reason, "Datacenter, hosting, or proxy networks are not allowed.", 403) {
				return v
			}
		}

		// 6e. Team Cymru shell ASN check: allocated >= 2019 (unless protected).
		if !protectedASN && v.ASN > 0 && cymruYear >= 2019 {
			reason := fmt.Sprintf("cymru_shell_asn:%d", cymruYear)
			if e.Cfg.TierASN == config.TierEnforce {
				e.Store.UpsertBannedASN(ctx, v.ASN, reason, "cymru", cc.Now, autoBanASNTTLSec)
			}
			if handleHit(e.Cfg.TierASN, "asn", reason, "Network is not eligible for faucet claims.", 403) {
				return v
			}
		}
	}

	// 7. Identity-graph velocity limits (/24 and ASN distinct-address velocity in 24h).
	if e.Cfg.TierVelocity != config.TierOff {
		if cc.Subnet24 != "" && e.Cfg.Slash24MaxAddrs24h > 0 {
			if n, err := e.Store.DistinctAddressesInSubnet24(ctx, cc.Subnet24, cc.Now-86400); err == nil {
				if n >= e.Cfg.Slash24MaxAddrs24h {
					if handleHit(e.Cfg.TierVelocity, "velocity", fmt.Sprintf("slash24_velocity:%d", n), "Too many distinct addresses from this network today.", 429) {
						return v
					}
				} else if n >= e.Cfg.Slash24MaxAddrs24h-1 {
					v.RiskScore += 25
				}
			}
		}
		if v.ASN > 0 && e.Cfg.ASNMaxAddrs24h > 0 {
			asnLimit := e.Cfg.ASNMaxAddrs24h
			if protectedASN {
				asnLimit *= 4 // consumer ISPs naturally share ASNs across many real users
			}
			if n, err := e.Store.DistinctAddressesInASN(ctx, v.ASN, cc.Now-86400); err == nil {
				if n >= asnLimit {
					if handleHit(e.Cfg.TierVelocity, "velocity", fmt.Sprintf("asn_velocity:%d", n), "Too many distinct addresses from this network today.", 429) {
						return v
					}
				} else if n >= (asnLimit*3)/4 {
					v.RiskScore += 20
				}
			}
		}
	}

	// 8. Single-use claim ticket check (page-load proof + min age + replay guard).
	if e.Cfg.TierTicket != config.TierOff {
		if err := e.VerifyClaimTicket(ctx, cc.ClaimTicket, cc.IPKey, cc.Now); err != nil {
			v.RiskScore += 25
			if handleHit(e.Cfg.TierTicket, "ticket", "ticket:"+err.Error(), "Invalid or expired claim session — reload the page and try again.", 400) {
				return v
			}
		}
	}

	// 9. Earned trust for clean returning signed-in wallets.
	if cc.WalletID != "" && e.Cfg.TrustedMinClaims > 0 {
		if clean, err := e.Store.WalletCleanClaims(ctx, cc.WalletID); err == nil && clean >= e.Cfg.TrustedMinClaims {
			v.Trusted = true
			v.RiskScore -= 30
			if v.RiskScore < 0 {
				v.RiskScore = 0
			}
		}
	}

	// 10. Soft risk signals & first-seen probation detection.
	if !v.Trusted && e.Cfg.TierProbation != config.TierOff {
		addrSeen, ipSeen, asnSeen, err := e.Store.HasPriorClaimFor(ctx, cc.Address, cc.IPKey, v.ASN)
		if err == nil && (!addrSeen && !ipSeen || (!asnSeen && v.ASN > 0)) {
			v.RiskScore += 40
			if !asnSeen && v.ASN > 0 {
				v.RiskScore += 15
			}
			if v.RiskScore >= e.Cfg.RiskProbThreshold {
				if e.Cfg.TierProbation == config.TierShadow {
					v.ShadowHits = append(v.ShadowHits, "probation:first_seen")
					e.Store.RecordAntibotEvent(ctx, store.AntibotEvent{
						CreatedAt: cc.Now, IP: cc.IP, IPKey: cc.IPKey, Address: cc.Address,
						ASN: v.ASN, Tier: "probation", Action: "would_block", Reason: "first_seen_probation", RiskScore: v.RiskScore,
					})
				} else {
					v.Probation = true
					e.Store.RecordAntibotEvent(ctx, store.AntibotEvent{
						CreatedAt: cc.Now, IP: cc.IP, IPKey: cc.IPKey, Address: cc.Address,
						ASN: v.ASN, Tier: "probation", Action: "probation", Reason: "first_seen_probation", RiskScore: v.RiskScore,
					})
				}
			}
		}
	}

	// 11. Soft risk score hard-deny threshold.
	if v.RiskScore >= e.Cfg.RiskDenyThreshold && e.Cfg.TierProbation == config.TierEnforce {
		if handleHit(config.TierEnforce, "risk", fmt.Sprintf("risk_score:%d", v.RiskScore), "Claim rejected by automated risk checks.", 403) {
			return v
		}
	}

	return v
}
