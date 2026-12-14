package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	defaultTurnstileURL = "https://challenges.cloudflare.com/turnstile/v0/siteverify"
	TurnstileActionDrip = "faucet_drip"
)

// TurnstileClient verifies Cloudflare Turnstile tokens (fail-closed when a
// secret is configured; blank secret disables the check).
type TurnstileClient struct {
	Endpoint  string
	Secret    string
	BindCdata bool
	HTTP      *http.Client
}

func NewTurnstileClient(secret string) *TurnstileClient {
	return &TurnstileClient{
		Endpoint: defaultTurnstileURL,
		Secret:   secret,
		HTTP:     &http.Client{Timeout: 5 * time.Second},
	}
}

// ComputeTurnstileCdata computes the expected 32-hex cdata binding token for
// (ip, address, session) so a solved Turnstile token cannot be replayed across
// different IPs, addresses, or sessions.
func ComputeTurnstileCdata(ip, address, session string) string {
	sum := sha256.Sum256([]byte(ip + "|" + address + "|" + session))
	return hex.EncodeToString(sum[:])[:32]
}

// Verify checks the Turnstile token without action/cdata binding.
func (t *TurnstileClient) Verify(ctx context.Context, token string) bool {
	return t.VerifyBound(ctx, token, "", "")
}

// VerifyBound checks the Turnstile token and, when BindCdata is true (or
// expectedAction/expectedCdata are non-empty and BindCdata is enabled), verifies
// Cloudflare's returned action and cdata fields match. Fail-closed on any error.
func (t *TurnstileClient) VerifyBound(ctx context.Context, token, expectedAction, expectedCdata string) bool {
	if t.Secret == "" {
		return true
	}
	if strings.TrimSpace(token) == "" {
		return false
	}
	form := url.Values{}
	form.Set("secret", t.Secret)
	form.Set("response", token)

	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, t.Endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		log.Printf("faucet: turnstile request build error: %v", err)
		return false
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := t.HTTP.Do(req)
	if err != nil {
		log.Printf("faucet: turnstile siteverify unreachable: %v", err)
		return false
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 16384))
	if err != nil {
		log.Printf("faucet: turnstile read error: %v", err)
		return false
	}
	var data struct {
		Success    bool     `json:"success"`
		Action     string   `json:"action"`
		Cdata      string   `json:"cdata"`
		ErrorCodes []string `json:"error-codes"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		log.Printf("faucet: turnstile invalid JSON (HTTP %d)", resp.StatusCode)
		return false
	}
	if !data.Success {
		log.Printf("faucet: turnstile rejected (HTTP %d): %v", resp.StatusCode, data.ErrorCodes)
		return false
	}
	if t.BindCdata {
		if expectedAction != "" && data.Action != expectedAction {
			log.Printf("faucet: turnstile action mismatch: got %q want %q", data.Action, expectedAction)
			return false
		}
		if expectedCdata != "" && data.Cdata != expectedCdata {
			log.Printf("faucet: turnstile cdata mismatch")
			return false
		}
	}
	return true
}
