package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mufalito/blocknetfaucet/internal/antibot"
	"github.com/mufalito/blocknetfaucet/internal/config"
	"github.com/mufalito/blocknetfaucet/internal/gateway"
	"github.com/mufalito/blocknetfaucet/internal/netutil"
	"github.com/mufalito/blocknetfaucet/internal/store"
)

const (
	maxJSONBodyBytes = 64 * 1024       // 64 KiB cap for JSON API bodies
	maxBannerBytes   = 5 * 1024 * 1024 // 5 MiB cap for remote banner downloads
	bannerCacheTTL   = 10 * time.Minute
	bannerCacheMax   = 64
)

type cachedBannerImg struct {
	data        []byte
	contentType string
	expiresAt   time.Time
}

// Server holds all HTTP dependencies, anti-bot engine, concurrency guards, and caches.
type Server struct {
	Cfg        config.Config
	Store      *store.Store
	Gateway    *gateway.Client
	Handles    *gateway.HandleResolver
	Geo        *gateway.GeoClient
	Turnstile  *gateway.TurnstileClient
	Antibot    *antibot.Engine
	BannerHTTP *http.Client

	// Now returns current unix time (overrideable in tests).
	Now func() time.Time
	// FailDelay is the brute-force slowdown duration (default 500ms; overrideable in tests).
	FailDelay time.Duration

	// Concurrency guard for /api/admin/referrals/pay: one payout per referrer at a time.
	refPayMu       sync.Mutex
	inFlightRefPay map[string]struct{}

	// Bounded in-memory cache for proxied remote banner images.
	bannerCacheMu sync.Mutex
	bannerCache   map[int64]cachedBannerImg
}

// New constructs a Server with production defaults (SSRF-safe banner client,
// Turnstile cdata binding option, and in-process anti-bot engine).
func New(cfg config.Config, st *store.Store) *Server {
	ts := gateway.NewTurnstileClient(cfg.TurnstileSecret)
	ts.BindCdata = cfg.TurnstileBindCdata

	s := &Server{
		Cfg:            cfg,
		Store:          st,
		Gateway:        gateway.NewClient(cfg.GatewayURL, cfg.PayoutAPIKey, cfg.AuthAPIKey),
		Handles:        gateway.NewHandleResolver(),
		Geo:            gateway.NewGeoClient(st),
		Turnstile:      ts,
		Antibot:        antibot.NewEngine(cfg, st),
		BannerHTTP:     netutil.NewSafeHTTPClient(10*time.Second, false),
		Now:            time.Now,
		FailDelay:      500 * time.Millisecond,
		inFlightRefPay: make(map[string]struct{}),
		bannerCache:    make(map[int64]cachedBannerImg),
	}
	s.Antibot.Now = func() time.Time { return s.Now() }
	return s
}

// Handler returns the root http.Handler with recovery, security headers, volume
// tracking, and routing.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("faucet: panic on %s %s: %v", r.Method, r.URL.Path, rec)
				if strings.HasPrefix(r.URL.Path, "/api/") {
					writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
				} else {
					http.Error(w, "internal error", http.StatusInternalServerError)
				}
			}
		}()

		// Global security headers.
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")

		path := r.URL.Path
		if strings.HasPrefix(path, "/api/") {
			if !strings.HasPrefix(path, "/api/banner-img/") {
				w.Header().Set("Cache-Control", "no-store")
			}
			// Auto-ban IP (/32) or IPv6 /64 after >100 /api/* hits in 6h
			// (admin endpoints excluded so operators cannot lock themselves out).
			if !strings.HasPrefix(path, "/api/admin/") {
				if s.Antibot.RecordAPIHit(r.Context(), s.clientIP(r), s.nowSec()) {
					writeError(w, http.StatusTooManyRequests, "Too many requests — temporarily blocked.")
					return
				}
			}
			s.routeAPI(w, r)
			return
		}

		if path == "/healthz" && r.Method == http.MethodGet {
			s.handleHealthz(w, r)
			return
		}
		if path == "/readyz" && r.Method == http.MethodGet {
			s.handleReadyz(w, r)
			return
		}
		if strings.HasPrefix(path, "/static/") {
			s.handleStatic(w, r)
			return
		}
		s.handleSPA(w, r)
	})
}

func (s *Server) routeAPI(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	m := r.Method

	switch {
	// Public
	case m == http.MethodGet && path == "/api/config":
		s.handleConfig(w, r)
	case m == http.MethodGet && path == "/api/recent":
		s.handleRecent(w, r)
	case m == http.MethodGet && strings.HasPrefix(path, "/api/banner-img/"):
		s.handleBannerImg(w, r, strings.TrimPrefix(path, "/api/banner-img/"))
	case m == http.MethodGet && strings.HasPrefix(path, "/api/ref/"):
		s.handleRef(w, r, strings.TrimPrefix(path, "/api/ref/"))
	case m == http.MethodPost && path == "/api/claim-ticket":
		s.handleClaimTicket(w, r)

	// Drip
	case m == http.MethodPost && path == "/api/drip":
		s.handleDrip(w, r)

	// Wallet sign-in & user dashboard
	case m == http.MethodPost && path == "/api/auth/challenge":
		s.handleAuthChallenge(w, r)
	case m == http.MethodPost && path == "/api/auth/verify":
		s.handleAuthVerify(w, r)
	case m == http.MethodPost && path == "/api/auth/signout":
		s.handleAuthSignout(w, r)
	case m == http.MethodGet && path == "/api/me":
		s.handleMe(w, r)
	case m == http.MethodGet && path == "/api/me/dashboard":
		s.handleMeDashboard(w, r)

	// Admin login (unauthenticated)
	case m == http.MethodPost && path == "/api/admin/login":
		s.handleAdminLogin(w, r)

	// Admin authenticated routes
	case strings.HasPrefix(path, "/api/admin/"):
		s.routeAdmin(w, r)

	default:
		writeError(w, http.StatusNotFound, "not found")
	}
}

func (s *Server) nowSec() int64 {
	return s.Now().Unix()
}

func (s *Server) clientIP(r *http.Request) string {
	return netutil.ClientIPWithTrusted(r, s.Cfg.IPHeader, s.Cfg.TrustedProxyCIDRs)
}

func (s *Server) isSecureRequest(r *http.Request) bool {
	if s.Cfg.CookieSecure || r.TLS != nil {
		return true
	}
	return strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func (s *Server) setCookie(w http.ResponseWriter, r *http.Request, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.isSecureRequest(r),
	})
}

func (s *Server) deleteCookie(w http.ResponseWriter, r *http.Request, name string) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.isSecureRequest(r),
	})
}

func getCookie(r *http.Request, name string) string {
	c, err := r.Cookie(name)
	if err != nil {
		return ""
	}
	return c.Value
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return err
		}
		return err
	}
	return nil
}

func parsePositiveID(raw string) (int64, bool) {
	if raw == "" || strings.Contains(raw, "/") {
		return 0, false
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func sleepCtx(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func truncateError(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

func (s *Server) invalidateBannerCache(id int64) {
	s.bannerCacheMu.Lock()
	delete(s.bannerCache, id)
	s.bannerCacheMu.Unlock()
}
