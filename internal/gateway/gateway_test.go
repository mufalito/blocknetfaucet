package gateway

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestParseHandleInput(t *testing.T) {
	if h, ok := ParseHandleInput("$saturn"); !ok || h != "saturn" {
		t.Fatalf("$saturn => (%q, %v)", h, ok)
	}
	if h, ok := ParseHandleInput("saturn"); !ok || h != "saturn" {
		t.Fatalf("saturn => (%q, %v)", h, ok)
	}
	if _, ok := ParseHandleInput("abcdefghijklmnopqrstuvwxyz"); ok {
		t.Fatal("26-char bare string should not match handle")
	}
	if _, ok := ParseHandleInput("$-bad"); ok {
		t.Fatal("leading hyphen should not match handle")
	}
}

func TestHandleResolverEd25519Verification(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	addr := "BNT123456789012345678901234567890"
	payloadBytes, _ := json.Marshal(map[string]any{
		"handle":          "saturn",
		"address":         addr,
		"updated_at_unix": 1700000000,
	})
	sig := ed25519.Sign(priv, payloadBytes)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/blocknet-id.json":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"signing_pubkey": base64.StdEncoding.EncodeToString(pub),
			})
		case "/api/v1/resolve/saturn":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"address":    addr,
				"payload":    string(payloadBytes),
				"sig":        base64.StdEncoding.EncodeToString(sig),
				"updated_at": 1700000000,
			})
		case "/api/v1/resolve/tampered":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"address":    addr,
				"payload":    string(payloadBytes),
				"sig":        base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize)),
				"updated_at": 1700000000,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	res := NewHandleResolver()
	res.WellKnownURL = ts.URL + "/.well-known/blocknet-id.json"
	res.ResolverBase = ts.URL + "/api/v1/resolve"

	ctx := context.Background()
	got := res.Resolve(ctx, "saturn")
	if got.Kind != HandleOK || got.Address != addr {
		t.Fatalf("valid handle = %+v, want ok/%s", got, addr)
	}
	if bad := res.Resolve(ctx, "tampered"); bad.Kind != HandleUnverified {
		t.Fatalf("tampered handle = %+v, want unverified", bad)
	}
	if miss := res.Resolve(ctx, "unknown"); miss.Kind != HandleNotFound {
		t.Fatalf("missing handle = %+v, want not_found", miss)
	}
}
