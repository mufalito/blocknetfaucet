package bnt

import (
	"fmt"
	"math"
	"strings"
)

const AtomicPerBNT int64 = 100_000_000

// ParseAtomic converts a plain decimal BNT string (e.g. "0.5", "10", "0.02000000")
// into an exact int64 atomic integer (1 BNT = 1e8). Fractional digits beyond 8
// are truncated toward zero, matching the legacy faucet behavior.
// Returns (0, false) for invalid, negative, zero, or overflowing inputs.
func ParseAtomic(raw string) (int64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}

	wholeStr := s
	fracStr := ""
	if idx := strings.IndexByte(s, '.'); idx >= 0 {
		wholeStr = s[:idx]
		fracStr = s[idx+1:]
		if strings.IndexByte(fracStr, '.') >= 0 {
			return 0, false
		}
	}
	if wholeStr == "" {
		return 0, false
	}

	var whole int64
	for i := 0; i < len(wholeStr); i++ {
		ch := wholeStr[i]
		if ch < '0' || ch > '9' {
			return 0, false
		}
		d := int64(ch - '0')
		if whole > (math.MaxInt64-d)/10 {
			return 0, false
		}
		whole = whole*10 + d
	}

	var frac int64
	for i := 0; i < len(fracStr); i++ {
		ch := fracStr[i]
		if ch < '0' || ch > '9' {
			return 0, false
		}
		if i < 8 {
			frac = frac*10 + int64(ch-'0')
		}
	}
	for i := len(fracStr); i < 8; i++ {
		frac *= 10
	}

	if whole > (math.MaxInt64-frac)/AtomicPerBNT {
		return 0, false
	}
	atomic := whole*AtomicPerBNT + frac
	if atomic <= 0 {
		return 0, false
	}
	return atomic, true
}

// Format renders an atomic int64 as a canonical decimal string with trailing
// fractional zeros stripped ("0.5", "1", "0"). Uses exact integer arithmetic.
func Format(atomic int64) string {
	if atomic == 0 {
		return "0"
	}
	neg := atomic < 0
	var u uint64
	if neg {
		u = uint64(-atomic)
	} else {
		u = uint64(atomic)
	}
	whole := u / uint64(AtomicPerBNT)
	frac := u % uint64(AtomicPerBNT)

	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	fmt.Fprintf(&b, "%d", whole)
	if frac > 0 {
		fracStr := fmt.Sprintf("%08d", frac)
		fracStr = strings.TrimRight(fracStr, "0")
		b.WriteByte('.')
		b.WriteString(fracStr)
	}
	return b.String()
}

// TruncateMiddle formats an address as "first14…last6" (rune-safe).
func TruncateMiddle(value string) string {
	r := []rune(value)
	if len(r) <= 20 {
		return value
	}
	return string(r[:14]) + "…" + string(r[len(r)-6:])
}

// TruncateTxid shortens a txid longer than 12 chars to "first12…".
func TruncateTxid(txid string) string {
	r := []rune(txid)
	if len(r) <= 12 {
		return txid
	}
	return string(r[:12]) + "…"
}
