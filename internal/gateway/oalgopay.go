package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	ExplorerTxPrefix = "https://explorer.blocknetcrypto.com/tx/"
	maxGatewayBody   = 64 * 1024
)

// Client talks to the oalgopay gateway (payouts and wallet sign-in auth).
type Client struct {
	BaseURL      string
	PayoutAPIKey string
	AuthAPIKey   string
	HTTP         *http.Client
}

// NewClient constructs an oalgopay gateway client with sensible timeouts.
func NewClient(baseURL, payoutAPIKey, authAPIKey string) *Client {
	return &Client{
		BaseURL:      strings.TrimRight(baseURL, "/"),
		PayoutAPIKey: payoutAPIKey,
		AuthAPIKey:   authAPIKey,
		HTTP: &http.Client{
			Timeout: 15 * time.Second,
		},
	}
}

// DripIdempotencyKey returns "faucet:<sha256(addr)[:32]>:<UTC YYYYMMDD>".
func DripIdempotencyKey(address string, now time.Time) string {
	day := now.UTC().Format("20060102")
	sum := sha256.Sum256([]byte(address))
	return fmt.Sprintf("faucet:%s:%s", hex.EncodeToString(sum[:])[:32], day)
}

// RefRewardIdempotencyKey returns "refreward:<sha256(referrer)[:16]>:<sha256(referees)[:16]>:<UTC YYYYMMDD>".
func RefRewardIdempotencyKey(referrer string, referees []string, now time.Time) string {
	day := now.UTC().Format("20060102")
	refSum := sha256.Sum256([]byte(referrer))
	setSum := sha256.Sum256([]byte(strings.Join(referees, ",")))
	return fmt.Sprintf("refreward:%s:%s:%s",
		hex.EncodeToString(refSum[:])[:16],
		hex.EncodeToString(setSum[:])[:16],
		day,
	)
}

type PayoutKind string

const (
	PayoutOK           PayoutKind = "ok"
	PayoutNetworkError PayoutKind = "network_error"
	PayoutHTTP         PayoutKind = "http"
)

type PayoutResult struct {
	Kind   PayoutKind
	Txid   string
	Status int
	Body   string
}

// RequestPayout POSTs a payout request to oalgopay. Amount travels as an exact
// decimal string.
func (c *Client) RequestPayout(ctx context.Context, address, amountBNT, idempotencyKey, memo string) PayoutResult {
	if memo == "" {
		memo = "faucet drip"
	}
	payload, _ := json.Marshal(map[string]string{
		"address":         address,
		"amount_bnt":      amountBNT,
		"memo":            memo,
		"idempotency_key": idempotencyKey,
	})

	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.BaseURL+"/api/v1/payouts", bytes.NewReader(payload))
	if err != nil {
		return PayoutResult{Kind: PayoutNetworkError}
	}
	req.Header.Set("Authorization", "Bearer "+c.PayoutAPIKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return PayoutResult{Kind: PayoutNetworkError}
	}
	defer resp.Body.Close()

	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, maxGatewayBody))
	if resp.StatusCode == http.StatusCreated {
		var data struct {
			Txid string `json:"txid"`
		}
		_ = json.Unmarshal(bodyBytes, &data)
		return PayoutResult{Kind: PayoutOK, Txid: data.Txid}
	}
	return PayoutResult{Kind: PayoutHTTP, Status: resp.StatusCode, Body: string(bodyBytes)}
}

type Challenge struct {
	Message string `json:"message"`
	Nonce   string `json:"nonce"`
}

// AuthChallenge mints a single-use sign-in challenge from oalgopay.
func (c *Client) AuthChallenge(ctx context.Context) (*Challenge, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.BaseURL+"/api/v1/auth/challenge", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.AuthAPIKey)

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gateway challenge HTTP %d", resp.StatusCode)
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxGatewayBody))
	if err != nil {
		return nil, err
	}
	var ch Challenge
	if err := json.Unmarshal(bodyBytes, &ch); err != nil || ch.Nonce == "" || ch.Message == "" {
		return nil, fmt.Errorf("malformed challenge response")
	}
	return &ch, nil
}

type VerifyVerdict string

const (
	VerdictOK           VerifyVerdict = "ok"
	VerdictInvalid      VerifyVerdict = "invalid"
	VerdictBadChallenge VerifyVerdict = "bad_challenge"
	VerdictBadInput     VerifyVerdict = "bad_input"
	VerdictLocked       VerifyVerdict = "locked"
	VerdictInfra        VerifyVerdict = "infra"
)

// AuthVerify asks oalgopay to verify a signed challenge.
func (c *Client) AuthVerify(ctx context.Context, nonce, address, signature string) VerifyVerdict {
	payload, _ := json.Marshal(map[string]string{
		"nonce":     nonce,
		"address":   address,
		"signature": signature,
	})
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.BaseURL+"/api/v1/auth/verify", bytes.NewReader(payload))
	if err != nil {
		return VerdictInfra
	}
	req.Header.Set("Authorization", "Bearer "+c.AuthAPIKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return VerdictInfra
	}
	defer resp.Body.Close()

	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, maxGatewayBody))
	switch resp.StatusCode {
	case http.StatusOK:
		var data struct {
			Verified *bool `json:"verified"`
		}
		if err := json.Unmarshal(bodyBytes, &data); err != nil || data.Verified == nil {
			return VerdictInfra
		}
		if *data.Verified {
			return VerdictOK
		}
		return VerdictInvalid
	case http.StatusUnauthorized:
		return VerdictInvalid
	case http.StatusBadRequest:
		return VerdictBadChallenge
	case http.StatusUnprocessableEntity:
		return VerdictBadInput
	case http.StatusTooManyRequests:
		return VerdictLocked
	default:
		return VerdictInfra
	}
}
