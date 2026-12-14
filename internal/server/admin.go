package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/mufalito/blocknetfaucet/internal/banners"
	"github.com/mufalito/blocknetfaucet/internal/bnt"
	"github.com/mufalito/blocknetfaucet/internal/gateway"
	"github.com/mufalito/blocknetfaucet/internal/netutil"
	"github.com/mufalito/blocknetfaucet/internal/store"
	"github.com/mufalito/blocknetfaucet/internal/timefmt"
)

var countryListRe = regexp.MustCompile(`^([A-Z]{2})(,[A-Z]{2})*$`)

func constantTimePasswordEq(a, b string) bool {
	ha := sha256.Sum256([]byte(a))
	hb := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

func (s *Server) handleAdminLogin(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	now := s.nowSec()
	ip := s.clientIP(r)

	if s.Store.IsLockedOut(ctx, ip, now) {
		writeError(w, http.StatusTooManyRequests, "Too many attempts, try again later")
		return
	}

	var body struct {
		Password string `json:"password"`
	}
	_ = decodeJSON(w, r, &body)

	if !constantTimePasswordEq(body.Password, s.Cfg.AdminPassword) {
		s.Store.RecordLoginFail(ctx, ip, now)
		sleepCtx(ctx, s.FailDelay)
		writeError(w, http.StatusUnauthorized, "wrong password")
		return
	}

	s.Store.ClearLoginFails(ctx, ip)
	token, err := s.Store.MintAdminToken(ctx, now)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	s.setCookie(w, r, "faucet_admin", token, int(store.AdminSessionTTL))
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) routeAdmin(w http.ResponseWriter, r *http.Request) {
	if !s.Store.AdminTokenValid(r.Context(), getCookie(r, "faucet_admin"), s.nowSec()) {
		writeError(w, http.StatusUnauthorized, "admin auth required")
		return
	}

	path := r.URL.Path
	m := r.Method

	switch {
	case m == http.MethodPost && path == "/api/admin/logout":
		s.handleAdminLogout(w, r)
	case m == http.MethodGet && path == "/api/admin/overview":
		s.handleAdminOverview(w, r)
	case m == http.MethodGet && path == "/api/admin/antibot":
		s.handleAdminAntibot(w, r)
	case m == http.MethodPost && path == "/api/admin/antibot/refresh":
		s.handleAdminAntibotRefresh(w, r)
	case m == http.MethodPost && path == "/api/admin/antibot/breaker/reset":
		s.handleAdminBreakerReset(w, r)
	case m == http.MethodPatch && path == "/api/admin/settings":
		s.handleAdminSettings(w, r)
	case m == http.MethodGet && path == "/api/admin/referrals":
		s.handleAdminReferrals(w, r)
	case m == http.MethodPost && path == "/api/admin/referrals/approve":
		s.handleAdminReferralApprove(w, r)
	case m == http.MethodDelete && strings.HasPrefix(path, "/api/admin/referrals/approve/"):
		rawRef := strings.TrimPrefix(path, "/api/admin/referrals/approve/")
		referee, err := url.PathUnescape(rawRef)
		if err != nil {
			referee = rawRef
		}
		s.handleAdminReferralUnapprove(w, r, referee)
	case m == http.MethodPost && path == "/api/admin/referrals/pay":
		s.handleAdminReferralsPay(w, r)
	case m == http.MethodPost && path == "/api/admin/bans":
		s.handleAdminBanAdd(w, r)
	case m == http.MethodDelete && strings.HasPrefix(path, "/api/admin/bans/"):
		s.handleAdminBanDelete(w, r, strings.TrimPrefix(path, "/api/admin/bans/"))
	case m == http.MethodPost && path == "/api/admin/banners":
		s.handleAdminBannerAdd(w, r)
	case m == http.MethodPost && strings.HasPrefix(path, "/api/admin/banners/") && strings.HasSuffix(path, "/toggle"):
		idStr := strings.TrimSuffix(strings.TrimPrefix(path, "/api/admin/banners/"), "/toggle")
		s.handleAdminBannerToggle(w, r, idStr)
	case m == http.MethodPatch && strings.HasPrefix(path, "/api/admin/banners/"):
		s.handleAdminBannerSlot(w, r, strings.TrimPrefix(path, "/api/admin/banners/"))
	case m == http.MethodDelete && strings.HasPrefix(path, "/api/admin/banners/"):
		s.handleAdminBannerDelete(w, r, strings.TrimPrefix(path, "/api/admin/banners/"))
	default:
		writeError(w, http.StatusNotFound, "not found")
	}
}

func (s *Server) handleAdminLogout(w http.ResponseWriter, r *http.Request) {
	s.Store.DestroyAdminToken(r.Context(), getCookie(r, "faucet_admin"))
	s.deleteCookie(w, r, "faucet_admin")
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleAdminOverview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	now := s.nowSec()

	settings, err := s.Store.GetSettings(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	capAtomic, _ := bnt.ParseAtomic(settings["daily_cap_bnt"])

	totalCount, err := s.Store.TotalSuccessfulClaims(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	daySum, dayCount, err := s.Store.DailySpentAtomic(ctx, now-86400)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	remAtomic := capAtomic - daySum
	if remAtomic < 0 {
		remAtomic = 0
	}

	claimRows, err := s.Store.RecentAllClaims(ctx, 50)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	claimsOut := make([]map[string]any, 0, len(claimRows))
	for _, row := range claimRows {
		txShort := ""
		txURL := ""
		if row.Txid != "" {
			txShort = bnt.TruncateTxid(row.Txid)
			txURL = gateway.ExplorerTxPrefix + row.Txid
		}
		claimsOut = append(claimsOut, map[string]any{
			"when":         timefmt.Humanize(now - row.CreatedAt),
			"address":      row.Address,
			"addressShort": bnt.TruncateMiddle(row.Address),
			"ip":           row.IP,
			"amountBnt":    bnt.Format(row.AmountAtomic),
			"txid":         txShort,
			"txUrl":        txURL,
			"error":        truncateError(row.Error, 80),
		})
	}

	banRows, err := s.Store.ListBans(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	bansOut := make([]map[string]any, 0, len(banRows))
	for _, row := range banRows {
		bansOut = append(bansOut, map[string]any{
			"id":     row.ID,
			"kind":   row.Kind,
			"value":  row.Value,
			"reason": row.Reason,
			"when":   timefmt.Humanize(now - row.CreatedAt),
		})
	}

	bannerRows, err := s.Store.ListBanners(ctx, false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	bannersOut := make([]map[string]any, 0, len(bannerRows))
	for _, row := range bannerRows {
		dims := "?"
		if row.Width != nil && row.Height != nil {
			dims = fmt.Sprintf("%d×%d", *row.Width, *row.Height)
		}
		eff := banners.EffectiveSlot(row.Slot, row.Width, row.Height)
		bannersOut = append(bannersOut, map[string]any{
			"id":            row.ID,
			"title":         row.Title,
			"imageUrl":      row.ImageURL,
			"linkUrl":       row.LinkURL,
			"active":        row.Active,
			"when":          timefmt.Humanize(now - row.CreatedAt),
			"width":         row.Width,
			"height":        row.Height,
			"dims":          dims,
			"slot":          row.Slot,
			"slotEffective": banners.SlotLabels[eff],
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"stats": map[string]any{
			"total":        totalCount,
			"dayCount":     dayCount,
			"dayBnt":       bnt.Format(daySum),
			"remainingBnt": bnt.Format(remAtomic),
		},
		"settings": settings,
		"claims":   claimsOut,
		"bans":     bansOut,
		"banners":  bannersOut,
		"antibot":  s.adminAntibotSummary(ctx, now),
	})
}

func (s *Server) handleAdminSettings(w http.ResponseWriter, r *http.Request) {
	var raw map[string]any
	if err := decodeJSON(w, r, &raw); err != nil || raw == nil {
		writeError(w, http.StatusBadRequest, "No fields to update")
		return
	}

	asStr := func(k string) string {
		v, ok := raw[k]
		if !ok || v == nil {
			return ""
		}
		switch t := v.(type) {
		case string:
			return t
		case float64:
			return strconv.FormatFloat(t, 'f', -1, 64)
		default:
			return ""
		}
	}

	updates := make(map[string]string)

	if _, ok := raw["amountBnt"]; ok {
		v := strings.TrimSpace(asStr("amountBnt"))
		if _, valid := bnt.ParseAtomic(v); !valid {
			writeError(w, http.StatusBadRequest, "Invalid amount, not saved")
			return
		}
		updates["amount_bnt"] = v
	}
	if _, ok := raw["dailyCapBnt"]; ok {
		v := strings.TrimSpace(asStr("dailyCapBnt"))
		if _, valid := bnt.ParseAtomic(v); !valid {
			writeError(w, http.StatusBadRequest, "Invalid amount, not saved")
			return
		}
		updates["daily_cap_bnt"] = v
	}
	if _, ok := raw["cooldownHours"]; ok {
		n, err := strconv.Atoi(strings.TrimSpace(asStr("cooldownHours")))
		if err != nil || n < 1 || n > 720 {
			writeError(w, http.StatusBadRequest, "Invalid cooldown, not saved")
			return
		}
		updates["cooldown_hours"] = strconv.Itoa(n)
	}
	if _, ok := raw["blockedCountries"]; ok {
		parts := strings.Split(asStr("blockedCountries"), ",")
		cleaned := make([]string, 0, len(parts))
		for _, p := range parts {
			p = strings.ToUpper(strings.TrimSpace(p))
			if p != "" {
				cleaned = append(cleaned, p)
			}
		}
		joined := strings.Join(cleaned, ",")
		if joined != "" && !countryListRe.MatchString(joined) {
			writeError(w, http.StatusBadRequest, "Invalid country list, not saved")
			return
		}
		updates["blocked_countries"] = joined
	}
	if _, ok := raw["donationAddress"]; ok {
		updates["donation_address"] = strings.TrimSpace(asStr("donationAddress"))
	}
	if _, ok := raw["referralMinClaims"]; ok {
		n, err := strconv.Atoi(strings.TrimSpace(asStr("referralMinClaims")))
		if err != nil || n < 1 || n > 10 {
			writeError(w, http.StatusBadRequest, "Invalid referral qualification, not saved")
			return
		}
		updates["referral_min_claims"] = strconv.Itoa(n)
	}
	if _, ok := raw["referralMinSpanHours"]; ok {
		n, err := strconv.Atoi(strings.TrimSpace(asStr("referralMinSpanHours")))
		if err != nil || n < 1 || n > 2160 {
			writeError(w, http.StatusBadRequest, "Invalid referral qualification, not saved")
			return
		}
		updates["referral_min_span_hours"] = strconv.Itoa(n)
	}
	if v, ok := raw["referralAutoApprove"]; ok {
		on := false
		switch t := v.(type) {
		case bool:
			on = t
		case string:
			on = t == "true" || t == "1"
		case float64:
			on = t == 1
		}
		if on {
			updates["referral_auto_approve"] = "1"
		} else {
			updates["referral_auto_approve"] = "0"
		}
	}
	if _, ok := raw["referralRewardBnt"]; ok {
		v := strings.TrimSpace(asStr("referralRewardBnt"))
		if _, valid := bnt.ParseAtomic(v); !valid {
			writeError(w, http.StatusBadRequest, "Invalid referral reward, not saved")
			return
		}
		updates["referral_reward_bnt"] = v
	}

	if _, ok := raw["hourlyCapBnt"]; ok {
		v := strings.TrimSpace(asStr("hourlyCapBnt"))
		if _, valid := bnt.ParseAtomic(v); !valid {
			writeError(w, http.StatusBadRequest, "Invalid amount, not saved")
			return
		}
		updates["hourly_cap_bnt"] = v
	}
	if v, ok := raw["requireSignedClaim"]; ok {
		on := false
		switch t := v.(type) {
		case bool:
			on = t
		case string:
			on = t == "true" || t == "1"
		case float64:
			on = t == 1
		}
		if on {
			updates["require_signed_claim"] = "1"
		} else {
			updates["require_signed_claim"] = "0"
		}
	}

	if len(updates) == 0 {
		writeError(w, http.StatusBadRequest, "No fields to update")
		return
	}
	if err := s.Store.UpdateSettings(r.Context(), updates); err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

type refereeReportDTO struct {
	Address              string   `json:"address"`
	AddressShort         string   `json:"addressShort"`
	ReferredWhen         string   `json:"referredWhen"`
	Claims               int      `json:"claims"`
	FirstWhen            string   `json:"firstWhen"`
	LastWhen             string   `json:"lastWhen"`
	SpanHours            int64    `json:"spanHours"`
	Qualified            bool     `json:"qualified"`
	Approved             bool     `json:"approved"`
	ApprovedWhen         string   `json:"approvedWhen"`
	Paid                 bool     `json:"paid"`
	PaidWhen             string   `json:"paidWhen"`
	Txid                 string   `json:"txid"`
	SharesIPWithReferrer bool     `json:"sharesIpWithReferrer"`
	IPs                  []string `json:"ips"`
}

type referrerReportDTO struct {
	Referrer           string             `json:"referrer"`
	ReferrerShort      string             `json:"referrerShort"`
	Code               *string            `json:"code"`
	Total              int                `json:"total"`
	Qualified          int                `json:"qualified"`
	UnpaidQualified    int                `json:"unpaidQualified"`
	PayableBNT         string             `json:"payableBnt"`
	SameIPFlag         bool               `json:"sameIpFlag"`
	DistinctRefereeIPs int                `json:"distinctRefereeIps"`
	Referees           []refereeReportDTO `json:"referees"`
}

type referralsReportDTO struct {
	MinClaims    int                 `json:"minClaims"`
	MinSpanHours int                 `json:"minSpanHours"`
	AutoApprove  bool                `json:"autoApprove"`
	RewardBNT    string              `json:"rewardBnt"`
	AmountBNT    string              `json:"amountBnt"`
	Referrers    []referrerReportDTO `json:"referrers"`
}

func (s *Server) buildReferralReport(ctx context.Context) (*referralsReportDTO, error) {
	settings, err := s.Store.GetSettings(ctx)
	if err != nil {
		return nil, err
	}
	minClaims := clampInt(parseIntDefault(settings["referral_min_claims"], 2), 1, 10)
	minSpanHours := clampInt(parseIntDefault(settings["referral_min_span_hours"], 48), 1, 2160)
	minSpanSec := int64(minSpanHours) * 3600
	autoApprove := settings["referral_auto_approve"] == "1"
	rewardAtomic, _ := bnt.ParseAtomic(settings["referral_reward_bnt"])
	now := s.nowSec()

	codeByAddr, err := s.Store.AllRefCodes(ctx)
	if err != nil {
		return nil, err
	}
	paidByReferee, err := s.Store.AllReferralPayouts(ctx)
	if err != nil {
		return nil, err
	}
	allRefs, err := s.Store.ListAllReferrals(ctx)
	if err != nil {
		return nil, err
	}

	// Preserve first-seen referrer order and collect all unique addresses for bulk stats.
	order := make([]string, 0)
	byReferrer := make(map[string][]store.Referral)
	allAddrs := make([]string, 0, len(allRefs)*2)
	for _, ref := range allRefs {
		if _, exists := byReferrer[ref.Referrer]; !exists {
			order = append(order, ref.Referrer)
			allAddrs = append(allAddrs, ref.Referrer)
		}
		byReferrer[ref.Referrer] = append(byReferrer[ref.Referrer], ref)
		allAddrs = append(allAddrs, ref.Referee)
	}

	statsByAddr, err := s.Store.BulkClaimStats(ctx, allAddrs)
	if err != nil {
		return nil, err
	}

	referrers := make([]referrerReportDTO, 0, len(order))
	for _, referrer := range order {
		refs := byReferrer[referrer]
		referrerIPs := make(map[string]struct{})
		for _, ip := range statsByAddr[referrer].IPs {
			referrerIPs[ip] = struct{}{}
		}
		allRefIPs := make(map[string]struct{})

		refDTOs := make([]refereeReportDTO, 0, len(refs))
		qualifiedCount := 0
		unpaidQualified := 0
		sameIPFlag := false

		for _, ref := range refs {
			st := statsByAddr[ref.Referee]
			sharesIP := false
			for _, ip := range st.IPs {
				allRefIPs[ip] = struct{}{}
				if _, match := referrerIPs[ip]; match {
					sharesIP = true
				}
			}
			if sharesIP {
				sameIPFlag = true
			}
			approved := ref.ApprovedAt != nil
			qualified := autoApprove || approved || store.StatsQualified(st, minClaims, minSpanSec, now)
			payout, hasPayout := paidByReferee[ref.Referee]
			paid := qualified && hasPayout
			if qualified {
				qualifiedCount++
				if !paid {
					unpaidQualified++
				}
			}

			firstWhen, lastWhen := "", ""
			var spanHours int64
			if st.Claims > 0 {
				firstWhen = timefmt.Humanize(now - st.FirstAt)
				lastWhen = timefmt.Humanize(now - st.LastAt)
				if diff := now - st.FirstAt; diff > 0 {
					spanHours = diff / 3600
				}
			}
			approvedWhen := ""
			if approved {
				approvedWhen = timefmt.Humanize(now - *ref.ApprovedAt)
			}
			paidWhen, txid := "", ""
			if hasPayout {
				paidWhen = timefmt.Humanize(now - payout.PaidAt)
				txid = payout.Txid
			}
			ips := st.IPs
			if ips == nil {
				ips = []string{}
			}
			refDTOs = append(refDTOs, refereeReportDTO{
				Address:              ref.Referee,
				AddressShort:         bnt.TruncateMiddle(ref.Referee),
				ReferredWhen:         timefmt.Humanize(now - ref.CreatedAt),
				Claims:               st.Claims,
				FirstWhen:            firstWhen,
				LastWhen:             lastWhen,
				SpanHours:            spanHours,
				Qualified:            qualified,
				Approved:             approved,
				ApprovedWhen:         approvedWhen,
				Paid:                 paid,
				PaidWhen:             paidWhen,
				Txid:                 txid,
				SharesIPWithReferrer: sharesIP,
				IPs:                  ips,
			})
		}

		var codePtr *string
		if c, ok := codeByAddr[referrer]; ok {
			cCopy := c
			codePtr = &cCopy
		}
		referrers = append(referrers, referrerReportDTO{
			Referrer:           referrer,
			ReferrerShort:      bnt.TruncateMiddle(referrer),
			Code:               codePtr,
			Total:              len(refDTOs),
			Qualified:          qualifiedCount,
			UnpaidQualified:    unpaidQualified,
			PayableBNT:         bnt.Format(rewardAtomic * int64(unpaidQualified)),
			SameIPFlag:         sameIPFlag,
			DistinctRefereeIPs: len(allRefIPs),
			Referees:           refDTOs,
		})
	}

	return &referralsReportDTO{
		MinClaims:    minClaims,
		MinSpanHours: minSpanHours,
		AutoApprove:  autoApprove,
		RewardBNT:    settings["referral_reward_bnt"],
		AmountBNT:    settings["amount_bnt"],
		Referrers:    referrers,
	}, nil
}

func (s *Server) handleAdminReferrals(w http.ResponseWriter, r *http.Request) {
	report, err := s.buildReferralReport(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func (s *Server) handleAdminReferralApprove(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Referee string `json:"referee"`
	}
	_ = decodeJSON(w, r, &body)
	referee := strings.TrimSpace(body.Referee)
	now := s.nowSec()
	ok, err := s.Store.SetReferralApproval(r.Context(), referee, &now)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, "No referral for that referee address")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleAdminReferralUnapprove(w http.ResponseWriter, r *http.Request, referee string) {
	ok, err := s.Store.SetReferralApproval(r.Context(), referee, nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, "No referral for that referee address")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleAdminReferralsPay(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var body struct {
		Referrer string `json:"referrer"`
	}
	_ = decodeJSON(w, r, &body)
	referrer := strings.TrimSpace(body.Referrer)

	// Serialize payouts per referrer so double-clicks cannot race.
	s.refPayMu.Lock()
	if _, busy := s.inFlightRefPay[referrer]; busy {
		s.refPayMu.Unlock()
		writeError(w, http.StatusConflict, "A referral payout for this address is already in progress")
		return
	}
	s.inFlightRefPay[referrer] = struct{}{}
	s.refPayMu.Unlock()
	defer func() {
		s.refPayMu.Lock()
		delete(s.inFlightRefPay, referrer)
		s.refPayMu.Unlock()
	}()

	settings, err := s.Store.GetSettings(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	rewardAtomic, ok := bnt.ParseAtomic(settings["referral_reward_bnt"])
	if !ok {
		writeError(w, http.StatusBadRequest, "Invalid referral reward — fix it in settings")
		return
	}

	report, err := s.buildReferralReport(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	var entry *referrerReportDTO
	for i := range report.Referrers {
		if report.Referrers[i].Referrer == referrer {
			entry = &report.Referrers[i]
			break
		}
	}
	if entry == nil {
		writeError(w, http.StatusNotFound, "No referrals for this address")
		return
	}

	due := make([]string, 0, len(entry.Referees))
	for _, ref := range entry.Referees {
		if ref.Qualified && !ref.Paid {
			due = append(due, ref.Address)
		}
	}
	if len(due) == 0 {
		writeError(w, http.StatusBadRequest, "Nothing to pay — no qualified unpaid referees")
		return
	}

	amountAtomic := rewardAtomic * int64(len(due))
	amountBNT := bnt.Format(amountAtomic)
	now := s.nowSec()
	idem := gateway.RefRewardIdempotencyKey(referrer, due, time.Unix(now, 0).UTC())
	result := s.Gateway.RequestPayout(ctx, referrer, amountBNT, idem, "referral reward")

	if result.Kind == gateway.PayoutNetworkError {
		writeError(w, http.StatusBadGateway, "gateway unreachable")
		return
	}
	if result.Kind != gateway.PayoutOK {
		if result.Status == http.StatusUnauthorized {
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
			writeError(w, http.StatusBadGateway, "Gateway rejected: "+detail)
			return
		}
		writeError(w, http.StatusBadGateway, fmt.Sprintf("gateway error (HTTP %d)", result.Status))
		return
	}

	if err := s.Store.RecordReferralPayouts(ctx, referrer, due, result.Txid, rewardAtomic, now); err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"txid":        result.Txid,
		"paid":        len(due),
		"amountBnt":   amountBNT,
		"explorerUrl": gateway.ExplorerTxPrefix + result.Txid,
	})
}

func (s *Server) handleAdminBanAdd(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Kind   string `json:"kind"`
		Value  string `json:"value"`
		Reason string `json:"reason"`
	}
	_ = decodeJSON(w, r, &body)
	kind := strings.TrimSpace(body.Kind)
	val := strings.TrimSpace(body.Value)
	reason := strings.TrimSpace(body.Reason)
	if (kind != "address" && kind != "ip") || val == "" {
		writeError(w, http.StatusBadRequest, "Invalid ban")
		return
	}
	if kind == "ip" {
		val = netutil.NormalizeIP(val)
	}
	if err := s.Store.AddBan(r.Context(), kind, val, reason, s.nowSec()); err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleAdminBanDelete(w http.ResponseWriter, r *http.Request, idStr string) {
	id, ok := parsePositiveID(idStr)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	if err := s.Store.DeleteBan(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleAdminBannerAdd(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title    string `json:"title"`
		ImageURL string `json:"imageUrl"`
		LinkURL  string `json:"linkUrl"`
		Slot     string `json:"slot"`
	}
	_ = decodeJSON(w, r, &body)

	title := strings.TrimSpace(body.Title)
	imageURL := strings.TrimSpace(body.ImageURL)
	linkURL := strings.TrimSpace(body.LinkURL)
	slotRaw := strings.TrimSpace(body.Slot)
	if slotRaw == "" {
		slotRaw = banners.SlotAuto
	}
	if title == "" {
		writeError(w, http.StatusBadRequest, "Title required")
		return
	}

	staticSrc := strings.HasPrefix(imageURL, "/static/")
	var staticFile string
	if staticSrc {
		f, ok := banners.ResolveStaticFile(s.Cfg.StaticDir, imageURL)
		if !ok {
			writeError(w, http.StatusBadRequest, "Static banner not found — path must be under /static/")
			return
		}
		staticFile = f
	}
	validImg := staticSrc || strings.HasPrefix(imageURL, "http://") || strings.HasPrefix(imageURL, "https://")
	validLink := strings.HasPrefix(linkURL, "http://") || strings.HasPrefix(linkURL, "https://")
	if !validImg || !validLink {
		writeError(w, http.StatusBadRequest, "Image must be http(s):// or /static/…; link must be http(s)://")
		return
	}

	var data []byte
	if staticSrc {
		b, err := os.ReadFile(staticFile)
		if err != nil {
			writeError(w, http.StatusBadRequest, "Static banner not found — path must be under /static/")
			return
		}
		data = b
	} else {
		if _, err := netutil.ValidatePublicURL(imageURL); err != nil {
			writeError(w, http.StatusBadRequest, "Could not fetch the image URL")
			return
		}
		b, _, status := s.fetchRemoteBanner(r, imageURL)
		if status != http.StatusOK || len(b) == 0 {
			writeError(w, http.StatusBadRequest, "Could not fetch the image URL")
			return
		}
		data = b
	}

	slot := banners.SlotAuto
	if banners.ValidSlot(slotRaw) {
		slot = slotRaw
	}
	var widthPtr, heightPtr *int
	if wPx, hPx, ok := banners.ImageSize(data); ok {
		widthPtr = &wPx
		heightPtr = &hPx
	}

	if err := s.Store.InsertBanner(r.Context(), title, imageURL, linkURL, slot, widthPtr, heightPtr, s.nowSec()); err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleAdminBannerSlot(w http.ResponseWriter, r *http.Request, idStr string) {
	id, ok := parsePositiveID(idStr)
	if !ok {
		writeError(w, http.StatusNotFound, "Banner not found")
		return
	}
	var body struct {
		Slot string `json:"slot"`
	}
	_ = decodeJSON(w, r, &body)
	slot := strings.TrimSpace(body.Slot)
	if !banners.ValidSlot(slot) {
		writeError(w, http.StatusBadRequest, "Unknown slot")
		return
	}
	found, err := s.Store.UpdateBannerSlot(r.Context(), id, slot)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, "Banner not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleAdminBannerToggle(w http.ResponseWriter, r *http.Request, idStr string) {
	id, ok := parsePositiveID(idStr)
	if !ok {
		writeError(w, http.StatusNotFound, "Banner not found")
		return
	}
	found, err := s.Store.ToggleBanner(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, "Banner not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleAdminBannerDelete(w http.ResponseWriter, r *http.Request, idStr string) {
	id, ok := parsePositiveID(idStr)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	if err := s.Store.DeleteBanner(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	s.invalidateBannerCache(id)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) adminAntibotSummary(ctx context.Context, now int64) map[string]any {
	denies, wouldBlocks, probations, _ := s.Store.AntibotEventSummary(ctx, now-86400)
	return map[string]any{
		"health":        s.Antibot.HealthStatus(ctx),
		"denies24h":     denies,
		"wouldBlocks24h": wouldBlocks,
		"probations24h": probations,
	}
}

func (s *Server) handleAdminAntibot(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	now := s.nowSec()
	events, _ := s.Store.RecentAntibotEvents(ctx, 100)
	autobans, _ := s.Store.ListAutoBans(ctx, now, 100)
	bannedASNs, _ := s.Store.ListBannedASNs(ctx, now, 100)
	denies, wouldBlocks, probations, _ := s.Store.AntibotEventSummary(ctx, now-86400)
	writeJSON(w, http.StatusOK, map[string]any{
		"health":         s.Antibot.HealthStatus(ctx),
		"denies24h":      denies,
		"wouldBlocks24h": wouldBlocks,
		"probations24h":  probations,
		"events":         events,
		"autobans":       autobans,
		"bannedAsns":     bannedASNs,
	})
}

func (s *Server) handleAdminAntibotRefresh(w http.ResponseWriter, r *http.Request) {
	s.Antibot.RefreshAll(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"health": s.Antibot.HealthStatus(r.Context()),
	})
}

func (s *Server) handleAdminBreakerReset(w http.ResponseWriter, r *http.Request) {
	s.Antibot.ResetCircuitBreaker()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
