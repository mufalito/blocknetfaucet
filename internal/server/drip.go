package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/mufalito/blocknetfaucet/internal/antibot"
	"github.com/mufalito/blocknetfaucet/internal/bnt"
	"github.com/mufalito/blocknetfaucet/internal/gateway"
	"github.com/mufalito/blocknetfaucet/internal/netutil"
	"github.com/mufalito/blocknetfaucet/internal/store"
	"github.com/mufalito/blocknetfaucet/internal/timefmt"
)

func (s *Server) handleDrip(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Address        string `json:"address"`
		TurnstileToken string `json:"turnstileToken"`
		ClaimTicket    string `json:"claimTicket"`
	}
	_ = decodeJSON(w, r, &body)

	rawInput := strings.TrimSpace(body.Address)
	turnstileToken := body.TurnstileToken
	claimTicket := strings.TrimSpace(body.ClaimTicket)
	if claimTicket == "" {
		claimTicket = strings.TrimSpace(r.Header.Get("X-Claim-Ticket"))
	}
	now := s.nowSec()
	ip := s.clientIP(r)
	ipKey := netutil.SubnetKey(ip)
	subnet24, _ := netutil.IPv4Slash24(ip)
	ctx := r.Context()

	// 0. Payout readiness gate: while enforced CIDR lists are empty or stale
	// beyond threshold, reject payouts with 503 while the site & /healthz stay up.
	if ready, _ := s.Antibot.IsReadyForPayouts(now); !ready {
		writeError(w, http.StatusServiceUnavailable, "Faucet protection lists are warming up or stale — try again shortly.")
		return
	}

	// 0b. Velocity circuit breaker check.
	if open, _ := s.Antibot.IsCircuitBreakerOpen(now); open {
		writeError(w, http.StatusServiceUnavailable, "Faucet payouts are temporarily paused due to high volume — try again shortly.")
		return
	}

	// 1. Manual IP ban check (exact IP or IPv6 /64 bucket).
	if banned, err := s.Store.IsBanned(ctx, "ip", ip); err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	} else if banned {
		writeError(w, http.StatusForbidden, "Your IP is banned from the faucet.")
		return
	}
	if ipKey != ip {
		if banned, err := s.Store.IsBanned(ctx, "ip", ipKey); err != nil {
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		} else if banned {
			writeError(w, http.StatusForbidden, "Your IP is banned from the faucet.")
			return
		}
	}

	// 2. blocknet.id handle resolution ("$saturn" or short bare handle).
	address := rawInput
	handle, isHandle := gateway.ParseHandleInput(rawInput)
	if isHandle {
		res := s.Handles.Resolve(ctx, handle)
		switch res.Kind {
		case gateway.HandleNotFound:
			writeError(w, http.StatusBadRequest, fmt.Sprintf("No blocknet.id name '%s' — check the spelling or paste a BNT address", handle))
			return
		case gateway.HandleOK:
			address = res.Address
		default:
			writeError(w, http.StatusBadGateway, "blocknet.id is unreachable — paste a BNT address instead")
			return
		}
	}

	// 3. Address shape prefilter (gateway core validates authoritatively).
	if len(address) < 20 || len(address) > 160 {
		writeError(w, http.StatusBadRequest, "That doesn't look like a BNT address")
		return
	}

	settings, err := s.Store.GetSettings(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	// 3b. REQUIRE_SIGNED_CLAIM (Blocknet stealth-address mitigation):
	// When enabled, require an active wallet sign-in session and bind cooldowns
	// to the authenticated wallet identity.
	userToken := getCookie(r, "faucet_user")
	walletID := s.Store.UserAddressFor(ctx, userToken, now)
	requireSigned := settings["require_signed_claim"] == "1"
	if requireSigned && walletID == "" {
		writeError(w, http.StatusUnauthorized, "Wallet sign-in is required to claim from this faucet.")
		return
	}

	// 4. Manual address ban (and wallet identity ban if signed in).
	if banned, err := s.Store.IsBanned(ctx, "address", address); err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	} else if banned {
		writeError(w, http.StatusForbidden, "This address is banned from the faucet.")
		return
	}
	if walletID != "" && walletID != address {
		if banned, err := s.Store.IsBanned(ctx, "address", walletID); err != nil {
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		} else if banned {
			writeError(w, http.StatusForbidden, "This wallet is banned from the faucet.")
			return
		}
	}

	// 5. Anti-bot intelligence evaluation (exemptions -> TTL auto-bans -> rezmoss/X4BNet
	// CIDRs -> PX11 -> ip-api/batch + Cymru DNS + ASN rules -> velocity
	// -> claim ticket -> earned trust -> risk/probation).
	verdict := s.Antibot.Evaluate(ctx, antibot.ClaimContext{
		IP:          ip,
		IPKey:       ipKey,
		Subnet24:    subnet24,
		Address:     address,
		WalletID:    walletID,
		ClaimTicket: claimTicket,
		Now:         now,
	})
	if !verdict.Allowed {
		writeError(w, verdict.HTTPStatus, verdict.PublicError)
		return
	}

	// 5b. Geo-block (fail-open: failure -> "XX", exempt/private -> "EX"/"PR", never blocked).
	if !verdict.Exempt {
		if blockedCSV := settings["blocked_countries"]; blockedCSV != "" {
			blocked := make(map[string]struct{})
			for _, cc := range strings.Split(blockedCSV, ",") {
				if cc != "" {
					blocked[cc] = struct{}{}
				}
			}
			if len(blocked) > 0 {
				cc := verdict.CountryCode
				if cc == "" || cc == "XX" {
					cc = s.Geo.Country(ctx, ip, now)
				}
				if _, isBlocked := blocked[cc]; isBlocked {
					writeError(w, http.StatusUnavailableForLegalReasons, "Faucet is not available in your region.")
					return
				}
			}
		}
	}

	// 6. Live settings sanity check.
	amountAtomic, okAmt := bnt.ParseAtomic(settings["amount_bnt"])
	capAtomic, okCap := bnt.ParseAtomic(settings["daily_cap_bnt"])
	hourlyCapAtomic, _ := bnt.ParseAtomic(settings["hourly_cap_bnt"])
	cooldownHours, errCD := strconv.Atoi(strings.TrimSpace(settings["cooldown_hours"]))
	cooldownS := int64(cooldownHours) * 3600
	if !okAmt || !okCap || errCD != nil || cooldownS <= 0 {
		writeError(w, http.StatusInternalServerError, "Faucet settings invalid — contact the operator")
		return
	}

	// 7. Probation delay & re-verdict for first-seen IP/address/ASN.
	if verdict.Probation && s.Cfg.ProbationDelayMs > 0 {
		sleepCtx(ctx, time.Duration(s.Cfg.ProbationDelayMs)*time.Millisecond)
		if ctx.Err() != nil {
			return
		}
		reNow := s.nowSec()
		if ab, active := s.Store.ActiveAutoBan(ctx, "ip", ipKey, reNow); active {
			writeError(w, http.StatusForbidden, "Claim blocked during verification: "+ab.Reason)
			return
		}
		if open, _ := s.Antibot.IsCircuitBreakerOpen(reNow); open {
			writeError(w, http.StatusServiceUnavailable, "Faucet payouts are temporarily paused — try again shortly.")
			return
		}
	}

	// 8. Atomic DB-transactional reservation: checks per-address cooldown,
	// per-IP/64 cooldown, per-wallet-identity cooldown, hourly burst cap,
	// and 24h daily cap in a single transaction, eliminating check-then-pay races!
	privateIP := netutil.IsPrivateIP(ip)
	res, err := s.Store.ReservePayout(ctx, store.ReserveRequest{
		Address:       address,
		WalletID:      walletID,
		IP:            ip,
		IPKey:         ipKey,
		PrivateIP:     privateIP,
		AmountAtomic:  amountAtomic,
		CooldownSec:   cooldownS,
		HourlyCap:     hourlyCapAtomic,
		DailyCap:      capAtomic,
		Now:           now,
		HoldTTLSec:    60,
		RequireSigned: requireSigned,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	switch res.ErrKind {
	case store.ReserveErrInFlight:
		writeError(w, http.StatusTooManyRequests, "A claim is already in progress; please wait")
		return
	case store.ReserveErrAddrCool:
		writeError(w, http.StatusTooManyRequests, fmt.Sprintf("Already claimed; try again in %s", timefmt.FormatHM(res.RemainingSec)))
		return
	case store.ReserveErrWalletCool:
		writeError(w, http.StatusTooManyRequests, fmt.Sprintf("This wallet already claimed; try again in %s", timefmt.FormatHM(res.RemainingSec)))
		return
	case store.ReserveErrIPCool:
		writeError(w, http.StatusTooManyRequests, fmt.Sprintf("This network already claimed; try again in %s", timefmt.FormatHM(res.RemainingSec)))
		return
	case store.ReserveErrHourlyCap:
		writeError(w, http.StatusTooManyRequests, "Hourly faucet burst budget reached, try again shortly")
		return
	case store.ReserveErrDailyCap:
		writeError(w, http.StatusTooManyRequests, "Daily faucet budget exhausted, back tomorrow")
		return
	}

	// Ensure reservation is released if we exit early before CommitReservation.
	committed := false
	defer func() {
		if !committed {
			_ = s.Store.ReleaseReservation(ctx, res.ID, false, address, amountAtomic, "", ip, ipKey, subnet24, verdict.ASN, walletID, now)
		}
	}()

	// 9. Human check (Turnstile, fail-closed when configured, optional action+cdata binding).
	// cdata is bound to (ipKey, session, ticketNonce) minted by /api/claim-ticket so the
	// Turnstile widget can bind cData on page load before the address is entered.
	ticketNonce, _ := s.Antibot.ExtractTicketNonce(claimTicket, ipKey)
	expectedCdata := gateway.ComputeTurnstileCdata(ipKey, userToken, ticketNonce)
	if !s.Turnstile.VerifyBound(ctx, turnstileToken, gateway.TurnstileActionDrip, expectedCdata) {
		writeError(w, http.StatusBadRequest, "Captcha verification failed — reload and try again")
		return
	}

	// 10. Payout queue rate-limiter.
	if err := s.Antibot.WaitPayoutSlot(ctx); err != nil {
		writeError(w, http.StatusServiceUnavailable, "Request cancelled")
		return
	}

	// 11. Payout via oalgopay gateway.
	idem := gateway.DripIdempotencyKey(address, time.Unix(now, 0).UTC())
	result := s.Gateway.RequestPayout(ctx, address, settings["amount_bnt"], idem, "faucet drip")

	// 12. Commit or release reservation + audit row.
	switch result.Kind {
	case gateway.PayoutNetworkError:
		committed = true
		_ = s.Store.ReleaseReservation(ctx, res.ID, true, address, amountAtomic, "gateway unreachable", ip, ipKey, subnet24, verdict.ASN, walletID, now)
		writeError(w, http.StatusBadGateway, "gateway unreachable")
		return

	case gateway.PayoutOK:
		committed = true
		_ = s.Store.CommitReservation(ctx, res.ID, address, amountAtomic, result.Txid, ip, ipKey, subnet24, verdict.ASN, walletID, now)
		s.Antibot.CheckVelocityBreaker(ctx, s.nowSec())

		// Referral capture (track-only, once per referee, no self-referrals).
		ref := getCookie(r, "faucet_ref")
		if refCodeRe.MatchString(ref) {
			if referrer, found, err := s.Store.AddressForRefCode(ctx, ref); err == nil && found && referrer != address {
				_ = s.Store.RecordReferral(ctx, referrer, address, now)
			}
		}
		s.deleteCookie(w, r, "faucet_ref")

		dest := address
		if isHandle {
			dest = fmt.Sprintf("$%s (%s)", handle, address)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"message": fmt.Sprintf("Sent %s BNT to %s", bnt.Format(amountAtomic), dest),
			"txid":    result.Txid,
			"address": address,
		})
		return

	default:
		committed = true
		if result.Status == http.StatusUnauthorized {
			_ = s.Store.ReleaseReservation(ctx, res.ID, true, address, amountAtomic, "faucet key invalid", ip, ipKey, subnet24, verdict.ASN, walletID, now)
			writeError(w, http.StatusInternalServerError, "faucet key invalid — check config")
			return
		}
		if result.Status == http.StatusUnprocessableEntity {
			detail := "core rejected"
			var parsed struct {
				Detail string `json:"detail"`
			}
			if err := json.Unmarshal([]byte(result.Body), &parsed); err == nil && parsed.Detail != "" {
				detail = parsed.Detail
			}
			_ = s.Store.ReleaseReservation(ctx, res.ID, true, address, amountAtomic, detail, ip, ipKey, subnet24, verdict.ASN, walletID, now)
			writeError(w, http.StatusBadGateway, "Gateway rejected: "+detail)
			return
		}
		errMsg := fmt.Sprintf("HTTP %d: %s", result.Status, truncateError(result.Body, 200))
		_ = s.Store.ReleaseReservation(ctx, res.ID, true, address, amountAtomic, errMsg, ip, ipKey, subnet24, verdict.ASN, walletID, now)
		writeError(w, http.StatusBadGateway, fmt.Sprintf("gateway error (HTTP %d)", result.Status))
		return
	}
}
