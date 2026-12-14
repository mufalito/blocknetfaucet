package server

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/mufalito/blocknetfaucet/internal/banners"
	"github.com/mufalito/blocknetfaucet/internal/bnt"
	"github.com/mufalito/blocknetfaucet/internal/gateway"
	"github.com/mufalito/blocknetfaucet/internal/netutil"
	"github.com/mufalito/blocknetfaucet/internal/timefmt"
)

var refCodeRe = regexp.MustCompile(`^[0-9a-f]{10}$`)

type bannerDTO struct {
	ID       int64  `json:"id"`
	Title    string `json:"title"`
	ImageURL string `json:"imageUrl"`
	LinkURL  string `json:"linkUrl"`
}

func (s *Server) bannerSlots(r *http.Request) (map[string][]bannerDTO, error) {
	slots := map[string][]bannerDTO{
		banners.SlotTop:     {},
		banners.SlotGrid:    {},
		banners.SlotSidebar: {},
		banners.SlotBottom:  {},
	}
	rows, err := s.Store.ListBanners(r.Context(), true)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		slot := banners.EffectiveSlot(row.Slot, row.Width, row.Height)
		slots[slot] = append(slots[slot], bannerDTO{
			ID:       row.ID,
			Title:    row.Title,
			ImageURL: "/api/banner-img/" + itoa64(row.ID),
			LinkURL:  row.LinkURL,
		})
	}
	return slots, nil
}

// handleHealthz is the liveness endpoint: returns 200 whenever the server and
// SQLite database are alive, even while anti-bot CIDR lists are warming up.
func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.Ping(r.Context()); err != nil {
		writeError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	health := s.Antibot.HealthStatus(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"readyForPayouts": health.ReadyForPayouts,
		"antibot":         health,
	})
}

// handleReadyz is the payout readiness endpoint: returns 503 while enforced
// CIDR lists are empty or stale beyond threshold, and 200 once ready.
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.Ping(r.Context()); err != nil {
		writeError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	health := s.Antibot.HealthStatus(r.Context())
	if !health.ReadyForPayouts {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"ok":     false,
			"reason": health.NotReadyReason,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"antibot": health,
	})
}

func (s *Server) handleClaimTicket(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	ipKey := netutil.SubnetKey(ip)
	userToken := getCookie(r, "faucet_user")
	now := s.nowSec()
	ticket, cdata, err := s.Antibot.MintClaimTicket(ipKey, userToken, now)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ticket":    ticket,
		"minAgeSec": s.Cfg.TicketMinAgeSec,
		"action":    gateway.TurnstileActionDrip,
		"cdata":     cdata,
	})
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	settings, err := s.Store.GetSettings(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	slots, err := s.bannerSlots(r)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"amountBnt":        settings["amount_bnt"],
		"cooldownHours":    settings["cooldown_hours"],
		"dailyCapBnt":      settings["daily_cap_bnt"],
		"donationAddress":  settings["donation_address"],
		"turnstileSitekey": s.Cfg.TurnstileSitekey,
		"signinEnabled":    s.Cfg.AuthAPIKey != "",
		"banners":          slots,
	})
}

func (s *Server) handleRecent(w http.ResponseWriter, r *http.Request) {
	rows, err := s.Store.RecentSuccessfulClaims(r.Context(), 10)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	now := s.nowSec()
	out := make([]map[string]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, map[string]string{
			"when":        timefmt.Humanize(now - row.CreatedAt),
			"address":     bnt.TruncateMiddle(row.Address),
			"addressFull": row.Address,
			"txid":        bnt.TruncateTxid(row.Txid),
			"txUrl":       gateway.ExplorerTxPrefix + row.Txid,
			"amountBnt":   bnt.Format(row.AmountAtomic),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"claims": out})
}

func (s *Server) handleRef(w http.ResponseWriter, r *http.Request, code string) {
	if refCodeRe.MatchString(code) {
		s.setCookie(w, r, "faucet_ref", code, 30*86400)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleBannerImg(w http.ResponseWriter, r *http.Request, idStr string) {
	id, ok := parsePositiveID(idStr)
	if !ok {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	imgURL, found, err := s.Store.GetBannerImageURL(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, "not found")
		return
	}

	if strings.HasPrefix(imgURL, "/static/") {
		target, ok := banners.ResolveStaticFile(s.Cfg.StaticDir, imgURL)
		if !ok {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		data, err := os.ReadFile(target)
		if err != nil {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		media := banners.StaticMediaType(target)
		writeBannerBytes(w, data, media)
		return
	}

	// Check in-memory cache for proxied remote banner.
	now := s.Now()
	s.bannerCacheMu.Lock()
	if hit, exists := s.bannerCache[id]; exists && hit.expiresAt.After(now) {
		s.bannerCacheMu.Unlock()
		writeBannerBytes(w, hit.data, hit.contentType)
		return
	}
	s.bannerCacheMu.Unlock()

	data, media, status := s.fetchRemoteBanner(r, imgURL)
	if status != http.StatusOK {
		if status == http.StatusUnsupportedMediaType {
			http.Error(w, "unsupported media type", http.StatusBadGateway)
		} else {
			http.Error(w, "gateway error", http.StatusBadGateway)
		}
		return
	}

	s.bannerCacheMu.Lock()
	if len(s.bannerCache) >= bannerCacheMax {
		for k, v := range s.bannerCache {
			if !v.expiresAt.After(now) {
				delete(s.bannerCache, k)
			}
		}
		if len(s.bannerCache) >= bannerCacheMax {
			s.bannerCache = make(map[int64]cachedBannerImg)
		}
	}
	s.bannerCache[id] = cachedBannerImg{data: data, contentType: media, expiresAt: now.Add(bannerCacheTTL)}
	s.bannerCacheMu.Unlock()

	writeBannerBytes(w, data, media)
}

func (s *Server) fetchRemoteBanner(r *http.Request, imgURL string) ([]byte, string, int) {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, imgURL, nil)
	if err != nil {
		return nil, "", http.StatusBadGateway
	}
	req.Header.Set("User-Agent", "bnt-faucet")

	resp, err := s.BannerHTTP.Do(req)
	if err != nil {
		return nil, "", http.StatusBadGateway
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", http.StatusBadGateway
	}

	// Read at most maxBannerBytes+1 to detect oversized responses cleanly.
	buf, err := io.ReadAll(io.LimitReader(resp.Body, maxBannerBytes+1))
	if err != nil || len(buf) == 0 || len(buf) > maxBannerBytes {
		return nil, "", http.StatusBadGateway
	}
	media := banners.SniffImageMedia(buf, resp.Header.Get("Content-Type"))
	if media == "" {
		return nil, "", http.StatusUnsupportedMediaType
	}
	return buf, media, http.StatusOK
}

func writeBannerBytes(w http.ResponseWriter, data []byte, media string) {
	w.Header().Set("Content-Type", media)
	w.Header().Set("Cache-Control", "public, max-age=3600")
	if media == "image/svg+xml" {
		// Prevent script execution if an SVG is opened directly.
		w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	target, ok := banners.ResolveStaticFile(s.Cfg.StaticDir, r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	http.ServeFile(w, r, target)
}

func (s *Server) handleSPA(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	distAbs, err := filepath.Abs(s.Cfg.ClientDistDir)
	if err != nil {
		http.Error(w, "client not built", http.StatusNotFound)
		return
	}

	// Try serving an existing asset from dist/client first.
	cleanPath := filepath.Clean("/" + r.URL.Path)
	if cleanPath != "/" {
		candidate := filepath.Join(distAbs, filepath.FromSlash(strings.TrimPrefix(cleanPath, "/")))
		if rel, err := filepath.Rel(distAbs, candidate); err == nil && !strings.HasPrefix(rel, "..") {
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				http.ServeFile(w, r, candidate)
				return
			}
		}
	}

	// SPA history fallback to index.html.
	indexPath := filepath.Join(distAbs, "index.html")
	if _, err := os.Stat(indexPath); err != nil {
		http.Error(w, "client not built — run npm run build:client", http.StatusNotFound)
		return
	}
	http.ServeFile(w, r, indexPath)
}

func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	neg := n < 0
	var u uint64
	if neg {
		u = uint64(-n)
	} else {
		u = uint64(n)
	}
	for u > 0 {
		i--
		buf[i] = byte('0' + u%10)
		u /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
