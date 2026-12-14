package server

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/mufalito/blocknetfaucet/internal/bnt"
	"github.com/mufalito/blocknetfaucet/internal/gateway"
	"github.com/mufalito/blocknetfaucet/internal/store"
	"github.com/mufalito/blocknetfaucet/internal/timefmt"
)

func (s *Server) handleAuthChallenge(w http.ResponseWriter, r *http.Request) {
	if s.Cfg.AuthAPIKey == "" {
		writeError(w, http.StatusNotFound, "Sign-in is disabled")
		return
	}
	ch, err := s.Gateway.AuthChallenge(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "Sign-in is temporarily unavailable, try again shortly")
		return
	}
	writeJSON(w, http.StatusOK, ch)
}

func (s *Server) handleAuthVerify(w http.ResponseWriter, r *http.Request) {
	if s.Cfg.AuthAPIKey == "" {
		writeError(w, http.StatusNotFound, "Sign-in is disabled")
		return
	}
	ctx := r.Context()
	now := s.nowSec()
	ip := s.clientIP(r)

	if s.Store.IsLockedOut(ctx, ip, now) {
		writeError(w, http.StatusTooManyRequests, "Too many attempts, try again later")
		return
	}

	var body struct {
		Nonce     string `json:"nonce"`
		Address   string `json:"address"`
		Signature string `json:"signature"`
	}
	_ = decodeJSON(w, r, &body)

	address := strings.TrimSpace(body.Address)
	if len(address) < 20 || len(address) > 160 {
		writeError(w, http.StatusBadRequest, "That doesn't look like a BNT address")
		return
	}

	verdict := s.Gateway.AuthVerify(ctx, strings.TrimSpace(body.Nonce), address, strings.TrimSpace(body.Signature))
	switch verdict {
	case gateway.VerdictBadChallenge:
		writeError(w, http.StatusBadRequest, "Challenge expired — reload the page")
		return
	case gateway.VerdictBadInput:
		writeError(w, http.StatusBadRequest, "That doesn't look like a BNT address or a valid signature")
		return
	case gateway.VerdictLocked:
		writeError(w, http.StatusTooManyRequests, "Too many attempts, try again later")
		return
	case gateway.VerdictInfra:
		writeError(w, http.StatusServiceUnavailable, "Signature verification unavailable, try again shortly")
		return
	case gateway.VerdictInvalid:
		s.Store.RecordLoginFail(ctx, ip, now)
		sleepCtx(ctx, s.FailDelay)
		writeError(w, http.StatusUnauthorized, "Invalid signature — sign the exact challenge text")
		return
	case gateway.VerdictOK:
		s.Store.ClearLoginFails(ctx, ip)
		token, err := s.Store.MintUserSession(ctx, address, now)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
		s.setCookie(w, r, "faucet_user", token, int(store.UserSessionTTL))
		writeJSON(w, http.StatusOK, map[string]string{"address": address})
		return
	default:
		writeError(w, http.StatusServiceUnavailable, "Signature verification unavailable, try again shortly")
	}
}

func (s *Server) handleAuthSignout(w http.ResponseWriter, r *http.Request) {
	s.Store.DestroyUserToken(r.Context(), getCookie(r, "faucet_user"))
	s.deleteCookie(w, r, "faucet_user")
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	addr := s.Store.UserAddressFor(r.Context(), getCookie(r, "faucet_user"), s.nowSec())
	if addr == "" {
		writeError(w, http.StatusUnauthorized, "Not signed in")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"address": addr})
}

func (s *Server) handleMeDashboard(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	now := s.nowSec()
	address := s.Store.UserAddressFor(ctx, getCookie(r, "faucet_user"), now)
	if address == "" {
		writeError(w, http.StatusUnauthorized, "Not signed in")
		return
	}

	settings, err := s.Store.GetSettings(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	cooldownHours, _ := strconv.Atoi(strings.TrimSpace(settings["cooldown_hours"]))
	cooldownS := int64(cooldownHours) * 3600

	claimRows, err := s.Store.ClaimsByAddress(ctx, address)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	history := make([]map[string]string, 0, len(claimRows))
	for _, row := range claimRows {
		txShort := ""
		txURL := ""
		if row.Txid != "" {
			txShort = bnt.TruncateTxid(row.Txid)
			txURL = gateway.ExplorerTxPrefix + row.Txid
		}
		history = append(history, map[string]string{
			"when":      timefmt.Humanize(now - row.CreatedAt),
			"amountBnt": bnt.Format(row.AmountAtomic),
			"txid":      txShort,
			"txUrl":     txURL,
			"error":     truncateError(row.Error, 80),
		})
	}

	totalCount, totalSum, lastAt, hasLast, err := s.Store.AddressClaimTotals(ctx, address)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	var remaining int64
	if hasLast && cooldownS > 0 {
		if rem := cooldownS - (now - lastAt); rem > 0 {
			remaining = rem
		}
	}

	code, _ := s.Store.GetOrMintRefCode(ctx, address, now)

	minClaims := clampInt(parseIntDefault(settings["referral_min_claims"], 2), 1, 10)
	minSpanHours := clampInt(parseIntDefault(settings["referral_min_span_hours"], 48), 1, 2160)
	minSpanSec := int64(minSpanHours) * 3600
	autoApprove := settings["referral_auto_approve"] == "1"
	rewardAtomic, _ := bnt.ParseAtomic(settings["referral_reward_bnt"])

	payouts, err := s.Store.ReferralPayoutsByReferrer(ctx, address)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	payoutByReferee := make(map[string]store.ReferralPayout, len(payouts))
	var earnedAtomic int64
	for _, p := range payouts {
		payoutByReferee[p.Referee] = p
		if p.AmountAtomic != nil {
			earnedAtomic += *p.AmountAtomic
		} else {
			earnedAtomic += rewardAtomic
		}
	}

	refs, err := s.Store.ListReferralsByReferrer(ctx, address)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	refAddrs := make([]string, 0, len(refs))
	for _, ref := range refs {
		refAddrs = append(refAddrs, ref.Referee)
	}
	statsByAddr, err := s.Store.BulkClaimStats(ctx, refAddrs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	referees := make([]map[string]any, 0, len(refs))
	for _, ref := range refs {
		st := statsByAddr[ref.Referee]
		p, paid := payoutByReferee[ref.Referee]
		paidWhen := ""
		txURL := ""
		if paid {
			paidWhen = timefmt.Humanize(now - p.PaidAt)
			txURL = gateway.ExplorerTxPrefix + p.Txid
		}
		referees = append(referees, map[string]any{
			"address":   ref.Referee,
			"when":      timefmt.Humanize(now - ref.CreatedAt),
			"qualified": autoApprove || ref.ApprovedAt != nil || store.StatsQualified(st, minClaims, minSpanSec, now),
			"paidWhen":  paidWhen,
			"txUrl":     txURL,
		})
	}

	var referralObj any
	if code != "" {
		origin := requestOrigin(r)
		referralObj = map[string]any{
			"code":         code,
			"refLink":      fmt.Sprintf("%s/?ref=%s", origin, code),
			"referees":     referees,
			"minClaims":    minClaims,
			"minSpanHours": minSpanHours,
			"rewardBnt":    bnt.Format(rewardAtomic),
			"earnedBnt":    bnt.Format(earnedAtomic),
			"paidCount":    len(payouts),
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"address": address,
		"history": history,
		"stats": map[string]any{
			"claims":   totalCount,
			"totalBnt": bnt.Format(totalSum),
			"next":     timefmt.FormatNext(remaining),
		},
		"referral": referralObj,
	})
}

func requestOrigin(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	host := r.Host
	if fwd := r.Header.Get("X-Forwarded-Host"); fwd != "" {
		host = strings.TrimSpace(strings.Split(fwd, ",")[0])
	}
	return scheme + "://" + host
}

func parseIntDefault(raw string, def int) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return def
	}
	return n
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
