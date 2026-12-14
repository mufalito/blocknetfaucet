package gateway

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	defaultResolverBase  = "https://blocknet.id/api/v1/resolve"
	defaultWellKnownURL  = "https://blocknet.id/.well-known/blocknet-id.json"
	resolveCacheTTL      = 60 * time.Second
	pubkeyCacheTTL       = time.Hour
	handleFetchTimeout   = 8 * time.Second
	maxHandleCacheSize   = 4096
)

var handleRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

type HandleKind string

const (
	HandleOK          HandleKind = "ok"
	HandleNotFound    HandleKind = "not_found"
	HandleUnverified  HandleKind = "unverified"
	HandleUnreachable HandleKind = "unreachable"
)

type HandleResolution struct {
	Kind    HandleKind
	Handle  string
	Address string
}

// ParseHandleInput reports whether input is a blocknet.id handle ("$saturn" or
// bare "saturn" shorter than 20 chars). Returns the normalized handle without
// the leading "$" when matched.
func ParseHandleInput(input string) (string, bool) {
	if strings.HasPrefix(input, "$") {
		h := input[1:]
		if handleRe.MatchString(h) {
			return h, true
		}
		return "", false
	}
	if len(input) < 20 && handleRe.MatchString(input) {
		return input, true
	}
	return "", false
}

type handleCacheEntry struct {
	expiresAt time.Time
	res       HandleResolution
}

// HandleResolver resolves blocknet.id handles and verifies Ed25519 signatures
// against the service's well-known signing pubkey, with bounded TTL caching.
type HandleResolver struct {
	ResolverBase string
	WellKnownURL string
	HTTP         *http.Client

	keyMu      sync.Mutex
	cachedKey  ed25519.PublicKey
	keyExpires time.Time

	cacheMu sync.Mutex
	cache   map[string]handleCacheEntry
}

func NewHandleResolver() *HandleResolver {
	return &HandleResolver{
		ResolverBase: defaultResolverBase,
		WellKnownURL: defaultWellKnownURL,
		HTTP:         &http.Client{Timeout: handleFetchTimeout},
		cache:        make(map[string]handleCacheEntry),
	}
}

func (r *HandleResolver) Resolve(ctx context.Context, handle string) HandleResolution {
	now := time.Now()
	r.cacheMu.Lock()
	if hit, ok := r.cache[handle]; ok && hit.expiresAt.After(now) {
		r.cacheMu.Unlock()
		return hit.res
	}
	r.cacheMu.Unlock()

	res := r.fetchAndVerify(ctx, handle)

	r.cacheMu.Lock()
	if len(r.cache) >= maxHandleCacheSize {
		// Evict expired entries first; if still full, clear map to stay bounded.
		for k, v := range r.cache {
			if !v.expiresAt.After(now) {
				delete(r.cache, k)
			}
		}
		if len(r.cache) >= maxHandleCacheSize {
			r.cache = make(map[string]handleCacheEntry)
		}
	}
	r.cache[handle] = handleCacheEntry{expiresAt: now.Add(resolveCacheTTL), res: res}
	r.cacheMu.Unlock()

	return res
}

type resolveEnvelope struct {
	Address   string          `json:"address"`
	Payload   string          `json:"payload"`
	Sig       string          `json:"sig"`
	UpdatedAt json.RawMessage `json:"updated_at"`
}

func (r *HandleResolver) fetchAndVerify(ctx context.Context, handle string) HandleResolution {
	reqCtx, cancel := context.WithTimeout(ctx, handleFetchTimeout)
	defer cancel()

	endpoint := strings.TrimRight(r.ResolverBase, "/") + "/" + url.PathEscape(handle)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return HandleResolution{Kind: HandleUnreachable}
	}
	resp, err := r.HTTP.Do(req)
	if err != nil {
		return HandleResolution{Kind: HandleUnreachable}
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return HandleResolution{Kind: HandleNotFound}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return HandleResolution{Kind: HandleUnreachable}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxGatewayBody))
	if err != nil {
		return HandleResolution{Kind: HandleUnreachable}
	}

	var env resolveEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return HandleResolution{Kind: HandleUnverified}
	}
	if env.Payload == "" || env.Sig == "" || env.Address == "" {
		return HandleResolution{Kind: HandleUnverified}
	}

	pub, ok := r.signingKey(ctx)
	if !ok {
		return HandleResolution{Kind: HandleUnverified}
	}
	sig, err := base64.StdEncoding.DecodeString(env.Sig)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return HandleResolution{Kind: HandleUnverified}
	}
	if !ed25519.Verify(pub, []byte(env.Payload), sig) {
		return HandleResolution{Kind: HandleUnverified}
	}

	var payload struct {
		Handle        string          `json:"handle"`
		Address       string          `json:"address"`
		UpdatedAtUnix json.RawMessage `json:"updated_at_unix"`
	}
	if err := json.Unmarshal([]byte(env.Payload), &payload); err != nil {
		return HandleResolution{Kind: HandleUnverified}
	}
	if payload.Handle != handle || payload.Address != env.Address {
		return HandleResolution{Kind: HandleUnverified}
	}
	if !jsonNumbersEqual(payload.UpdatedAtUnix, env.UpdatedAt) {
		return HandleResolution{Kind: HandleUnverified}
	}
	return HandleResolution{Kind: HandleOK, Handle: handle, Address: env.Address}
}

func (r *HandleResolver) signingKey(ctx context.Context) (ed25519.PublicKey, bool) {
	now := time.Now()
	r.keyMu.Lock()
	if len(r.cachedKey) == ed25519.PublicKeySize && r.keyExpires.After(now) {
		k := r.cachedKey
		r.keyMu.Unlock()
		return k, true
	}
	r.keyMu.Unlock()

	reqCtx, cancel := context.WithTimeout(ctx, handleFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, r.WellKnownURL, nil)
	if err != nil {
		return nil, false
	}
	resp, err := r.HTTP.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxGatewayBody))
	if err != nil {
		return nil, false
	}
	var wk struct {
		SigningPubkey string `json:"signing_pubkey"`
	}
	if err := json.Unmarshal(body, &wk); err != nil {
		return nil, false
	}
	raw, err := base64.StdEncoding.DecodeString(wk.SigningPubkey)
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil, false
	}
	key := ed25519.PublicKey(raw)

	r.keyMu.Lock()
	r.cachedKey = key
	r.keyExpires = now.Add(pubkeyCacheTTL)
	r.keyMu.Unlock()
	return key, true
}

func jsonNumbersEqual(a, b json.RawMessage) bool {
	sa := strings.TrimSpace(string(a))
	sb := strings.TrimSpace(string(b))
	if sa == "" || sb == "" {
		return false
	}
	return sa == sb
}
