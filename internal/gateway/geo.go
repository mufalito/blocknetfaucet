package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/mufalito/blocknetfaucet/internal/netutil"
	"github.com/mufalito/blocknetfaucet/internal/store"
)

// GeoClient resolves client IP addresses to 2-letter ISO country codes via
// ip-api.com with a 24 h SQLite cache. Private IPs resolve "PR" (never looked
// up, never blocked). Any lookup failure resolves "XX" (fail-open, uncached).
type GeoClient struct {
	BaseURL string
	Store   *store.Store
	HTTP    *http.Client
}

func NewGeoClient(st *store.Store) *GeoClient {
	return &GeoClient{
		BaseURL: "http://ip-api.com/json",
		Store:   st,
		HTTP:    &http.Client{Timeout: 5 * time.Second},
	}
}

func (g *GeoClient) Country(ctx context.Context, ip string, now int64) string {
	if netutil.IsPrivateIP(ip) {
		return "PR"
	}
	if cached, ok := g.Store.GetGeoCache(ctx, ip, now); ok {
		return cached
	}

	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	endpoint := strings.TrimRight(g.BaseURL, "/") + "/" + url.PathEscape(ip) + "?fields=status,countryCode"
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "XX"
	}
	resp, err := g.HTTP.Do(req)
	if err != nil {
		return "XX"
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if err != nil {
		return "XX"
	}
	var data struct {
		Status      string `json:"status"`
		CountryCode string `json:"countryCode"`
	}
	if err := json.Unmarshal(body, &data); err != nil || data.Status != "success" {
		return "XX"
	}
	cc := strings.ToUpper(strings.TrimSpace(data.CountryCode))
	if len(cc) != 2 {
		return "XX"
	}
	g.Store.SetGeoCache(ctx, ip, cc, now)
	return cc
}
