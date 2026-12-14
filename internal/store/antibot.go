package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ReservationStatus values for atomic payout_reservations.
const (
	ResPending   = "pending"
	ResCommitted = "committed"
	ResReleased  = "released"
)

// ReserveRequest holds all parameters for an atomic DB-transactional payout reservation.
type ReserveRequest struct {
	Address       string
	WalletID      string // authenticated wallet identity when signed in
	IP            string
	IPKey         string // IPv4 /32 or IPv6 /64
	PrivateIP     bool
	AmountAtomic  int64
	CooldownSec   int64
	HourlyCap     int64
	DailyCap      int64
	Now           int64
	HoldTTLSec    int64 // default 60s
	RequireSigned bool
}

// ReserveErrorKind distinguishes why ReservePayout rejected a claim.
type ReserveErrorKind string

const (
	ReserveErrNone        ReserveErrorKind = ""
	ReserveErrAddrCool    ReserveErrorKind = "address_cooldown"
	ReserveErrIPCool      ReserveErrorKind = "ip_cooldown"
	ReserveErrWalletCool  ReserveErrorKind = "wallet_cooldown"
	ReserveErrHourlyCap   ReserveErrorKind = "hourly_cap"
	ReserveErrDailyCap    ReserveErrorKind = "daily_cap"
	ReserveErrInFlight    ReserveErrorKind = "in_flight"
)

type ReserveResult struct {
	ID            int64
	ErrKind       ReserveErrorKind
	RemainingSec  int64
}

func (s *Store) migrateAntibot() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS payout_reservations (
			id INTEGER PRIMARY KEY AUTOINCREMENT NOT NULL,
			address TEXT NOT NULL,
			wallet_id TEXT NOT NULL DEFAULT '',
			ip_key TEXT NOT NULL,
			amount_atomic INTEGER NOT NULL,
			status TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			expires_at INTEGER NOT NULL
		);`,
		`CREATE INDEX IF NOT EXISTS idx_res_status_created ON payout_reservations (status, created_at);`,
		`CREATE INDEX IF NOT EXISTS idx_res_addr ON payout_reservations (address, status);`,
		`CREATE INDEX IF NOT EXISTS idx_res_ip ON payout_reservations (ip_key, status);`,
		`CREATE TABLE IF NOT EXISTS ip_intel_cache (
			ip TEXT PRIMARY KEY NOT NULL,
			country_code TEXT NOT NULL DEFAULT '',
			country TEXT NOT NULL DEFAULT '',
			asn INTEGER NOT NULL DEFAULT 0,
			as_name TEXT NOT NULL DEFAULT '',
			hosting INTEGER NOT NULL DEFAULT 0,
			proxy INTEGER NOT NULL DEFAULT 0,
			domain TEXT NOT NULL DEFAULT '',
			looked_at INTEGER NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS asn_intel_cache (
			asn INTEGER PRIMARY KEY NOT NULL,
			as_name TEXT NOT NULL DEFAULT '',
			alloc_year INTEGER NOT NULL DEFAULT 0,
			cymru_checked_at INTEGER NOT NULL DEFAULT 0,
			geo_usage_type TEXT NOT NULL DEFAULT '',
			geo_proxy_type TEXT NOT NULL DEFAULT '',
			geo_bad INTEGER NOT NULL DEFAULT 0,
			geo_checked_at INTEGER NOT NULL DEFAULT 0,
			updated_at INTEGER NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS banned_asns (
			asn INTEGER PRIMARY KEY NOT NULL,
			reason TEXT NOT NULL,
			source TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			expires_at INTEGER NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS autobans (
			id INTEGER PRIMARY KEY AUTOINCREMENT NOT NULL,
			kind TEXT NOT NULL,
			value TEXT NOT NULL,
			reason TEXT NOT NULL,
			source TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			expires_at INTEGER NOT NULL
		);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_autobans_kind_value ON autobans (kind, value);`,
		`CREATE INDEX IF NOT EXISTS idx_autobans_expires ON autobans (expires_at);`,
		`CREATE TABLE IF NOT EXISTS api_hits (
			ip_key TEXT NOT NULL,
			bucket_min INTEGER NOT NULL,
			hits INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (ip_key, bucket_min)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_api_hits_bucket ON api_hits (bucket_min);`,
		`CREATE TABLE IF NOT EXISTS antibot_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT NOT NULL,
			created_at INTEGER NOT NULL,
			ip TEXT NOT NULL,
			ip_key TEXT NOT NULL,
			address TEXT NOT NULL DEFAULT '',
			asn INTEGER NOT NULL DEFAULT 0,
			tier TEXT NOT NULL,
			action TEXT NOT NULL,
			reason TEXT NOT NULL,
			risk_score INTEGER NOT NULL DEFAULT 0
		);`,
		`CREATE INDEX IF NOT EXISTS idx_antibot_events_time ON antibot_events (created_at);`,
		`CREATE TABLE IF NOT EXISTS intel_quota (
			source TEXT NOT NULL,
			day_utc TEXT NOT NULL,
			used INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (source, day_utc)
		);`,
		`CREATE TABLE IF NOT EXISTS used_tickets (
			nonce TEXT PRIMARY KEY NOT NULL,
			expires_at INTEGER NOT NULL
		);`,
	}
	for _, stmt := range stmts {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("antibot migrate: %w", err)
		}
	}

	// Extend claims with identity-graph columns idempotently for legacy faucet.db upgrades.
	extraCols := [][3]string{
		{"claims", "ip_key", "TEXT NOT NULL DEFAULT ''"},
		{"claims", "subnet24", "TEXT NOT NULL DEFAULT ''"},
		{"claims", "asn", "INTEGER NOT NULL DEFAULT 0"},
		{"claims", "wallet_id", "TEXT NOT NULL DEFAULT ''"},
	}
	for _, col := range extraCols {
		if err := s.ensureColumn(col[0], col[1], col[2]); err != nil {
			return err
		}
	}

	extraIdxs := []string{
		`CREATE INDEX IF NOT EXISTS idx_claims_ip_key_time ON claims (ip_key, created_at);`,
		`CREATE INDEX IF NOT EXISTS idx_claims_subnet24_time ON claims (subnet24, created_at);`,
		`CREATE INDEX IF NOT EXISTS idx_claims_asn_time ON claims (asn, created_at);`,
		`CREATE INDEX IF NOT EXISTS idx_claims_wallet_time ON claims (wallet_id, created_at);`,
	}
	for _, idx := range extraIdxs {
		if _, err := s.db.Exec(idx); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) cleanupAntibot(ctx context.Context, now int64) error {
	minBucket := (now / 60) - 360 // 6 hours
	queries := []struct {
		q    string
		args []any
	}{
		{`DELETE FROM payout_reservations WHERE status = 'pending' AND expires_at < ?`, []any{now}},
		{`DELETE FROM payout_reservations WHERE status != 'pending' AND created_at < ?`, []any{now - 172800}},
		{`DELETE FROM ip_intel_cache WHERE looked_at < ?`, []any{now - 86400}},
		{`DELETE FROM autobans WHERE expires_at > 0 AND expires_at < ?`, []any{now}},
		{`DELETE FROM banned_asns WHERE expires_at > 0 AND expires_at < ?`, []any{now}},
		{`DELETE FROM api_hits WHERE bucket_min < ?`, []any{minBucket}},
		{`DELETE FROM used_tickets WHERE expires_at < ?`, []any{now}},
		{`DELETE FROM antibot_events WHERE created_at < ?`, []any{now - 14*86400}},
	}
	for _, item := range queries {
		if _, err := s.db.ExecContext(ctx, item.q, item.args...); err != nil {
			return err
		}
	}
	return nil
}

// ReservePayout atomically validates cooldowns (address, IP/64, signed-in wallet),
// hourly burst cap, and 24h daily cap inside a single SQLite write transaction,
// then inserts a pending reservation so concurrent claims can NEVER overshoot caps
// or race past cooldowns.
func (s *Store) ReservePayout(ctx context.Context, req ReserveRequest) (ReserveResult, error) {
	if req.HoldTTLSec <= 0 {
		req.HoldTTLSec = 60
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ReserveResult{}, err
	}
	defer tx.Rollback()

	// Expire stale pending reservations first.
	if _, err := tx.ExecContext(ctx, `UPDATE payout_reservations SET status = ? WHERE status = ? AND expires_at <= ?`, ResReleased, ResPending, req.Now); err != nil {
		return ReserveResult{}, err
	}

	// 1. Check in-flight reservation for this address.
	var inFlight int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM payout_reservations WHERE address = ? AND status = ?`, req.Address, ResPending).Scan(&inFlight); err != nil {
		return ReserveResult{}, err
	}
	if inFlight > 0 {
		return ReserveResult{ErrKind: ReserveErrInFlight}, nil
	}

	// 2. Check per-address cooldown on committed claims.
	var lastAddr sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(created_at) FROM claims WHERE address = ? AND txid IS NOT NULL`, req.Address).Scan(&lastAddr); err != nil {
		return ReserveResult{}, err
	}
	if lastAddr.Valid {
		if rem := req.CooldownSec - (req.Now - lastAddr.Int64); rem > 0 {
			return ReserveResult{ErrKind: ReserveErrAddrCool, RemainingSec: rem}, nil
		}
	}

	// 3. Check signed-in wallet identity cooldown (mitigates stealth address rotation).
	if req.WalletID != "" {
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM payout_reservations WHERE wallet_id = ? AND status = ?`, req.WalletID, ResPending).Scan(&inFlight); err != nil {
			return ReserveResult{}, err
		}
		if inFlight > 0 {
			return ReserveResult{ErrKind: ReserveErrInFlight}, nil
		}
		var lastWallet sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT MAX(created_at) FROM claims WHERE wallet_id = ? AND txid IS NOT NULL`, req.WalletID).Scan(&lastWallet); err != nil {
			return ReserveResult{}, err
		}
		if lastWallet.Valid {
			if rem := req.CooldownSec - (req.Now - lastWallet.Int64); rem > 0 {
				return ReserveResult{ErrKind: ReserveErrWalletCool, RemainingSec: rem}, nil
			}
		}
	}

	// 4. Check per-IP/64 cooldown (private IPs exempt).
	if !req.PrivateIP && req.IPKey != "" {
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM payout_reservations WHERE ip_key = ? AND status = ?`, req.IPKey, ResPending).Scan(&inFlight); err != nil {
			return ReserveResult{}, err
		}
		if inFlight > 0 {
			return ReserveResult{ErrKind: ReserveErrInFlight}, nil
		}
		var lastIP sql.NullInt64
		if err := tx.QueryRowContext(ctx, `
			SELECT MAX(created_at) FROM claims
			WHERE txid IS NOT NULL AND (ip_key = ? OR (ip_key = '' AND ip = ?))
		`, req.IPKey, req.IP).Scan(&lastIP); err != nil {
			return ReserveResult{}, err
		}
		if lastIP.Valid {
			if rem := req.CooldownSec - (req.Now - lastIP.Int64); rem > 0 {
				return ReserveResult{ErrKind: ReserveErrIPCool, RemainingSec: rem}, nil
			}
		}
	}

	// 5. Hourly burst cap (committed claims + pending reservations in trailing 1h).
	if req.HourlyCap > 0 {
		var spentHour, pendingHour int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(amount_atomic), 0) FROM claims WHERE txid IS NOT NULL AND created_at > ?`, req.Now-3600).Scan(&spentHour); err != nil {
			return ReserveResult{}, err
		}
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(amount_atomic), 0) FROM payout_reservations WHERE status = ? AND created_at > ?`, ResPending, req.Now-3600).Scan(&pendingHour); err != nil {
			return ReserveResult{}, err
		}
		if spentHour+pendingHour+req.AmountAtomic > req.HourlyCap {
			return ReserveResult{ErrKind: ReserveErrHourlyCap}, nil
		}
	}

	// 6. Daily 24h cap (committed claims + pending reservations in trailing 24h).
	var spentDay, pendingDay int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(amount_atomic), 0) FROM claims WHERE txid IS NOT NULL AND created_at > ?`, req.Now-86400).Scan(&spentDay); err != nil {
		return ReserveResult{}, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(amount_atomic), 0) FROM payout_reservations WHERE status = ? AND created_at > ?`, ResPending, req.Now-86400).Scan(&pendingDay); err != nil {
		return ReserveResult{}, err
	}
	if spentDay+pendingDay+req.AmountAtomic > req.DailyCap {
		return ReserveResult{ErrKind: ReserveErrDailyCap}, nil
	}

	// 7. Insert pending reservation.
	res, err := tx.ExecContext(ctx, `
		INSERT INTO payout_reservations (address, wallet_id, ip_key, amount_atomic, status, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, req.Address, req.WalletID, req.IPKey, req.AmountAtomic, ResPending, req.Now, req.Now+req.HoldTTLSec)
	if err != nil {
		return ReserveResult{}, err
	}
	id, _ := res.LastInsertId()

	if err := tx.Commit(); err != nil {
		return ReserveResult{}, err
	}
	return ReserveResult{ID: id}, nil
}

// CommitReservation marks a reservation committed and writes the claim row atomically.
func (s *Store) CommitReservation(ctx context.Context, resID int64, address string, amountAtomic int64, txid, ip, ipKey, subnet24 string, asn uint32, walletID string, now int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `UPDATE payout_reservations SET status = ? WHERE id = ?`, ResCommitted, resID); err != nil {
		return err
	}
	var ipArg any
	if ip != "" {
		ipArg = ip
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO claims (address, amount_atomic, txid, error, created_at, ip, ip_key, subnet24, asn, wallet_id)
		VALUES (?, ?, ?, NULL, ?, ?, ?, ?, ?, ?)
	`, address, amountAtomic, txid, now, ipArg, ipKey, subnet24, asn, walletID); err != nil {
		return err
	}
	return tx.Commit()
}

// ReleaseReservation releases a pending reservation and optionally records a failed claim audit row.
func (s *Store) ReleaseReservation(ctx context.Context, resID int64, recordFail bool, address string, amountAtomic int64, errMsg, ip, ipKey, subnet24 string, asn uint32, walletID string, now int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `UPDATE payout_reservations SET status = ? WHERE id = ?`, ResReleased, resID); err != nil {
		return err
	}
	if recordFail {
		var ipArg any
		if ip != "" {
			ipArg = ip
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO claims (address, amount_atomic, txid, error, created_at, ip, ip_key, subnet24, asn, wallet_id)
			VALUES (?, ?, NULL, ?, ?, ?, ?, ?, ?, ?)
		`, address, amountAtomic, errMsg, now, ipArg, ipKey, subnet24, asn, walletID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// --- Identity Graph & Earned Trust Queries ---

func (s *Store) DistinctAddressesInSubnet24(ctx context.Context, subnet24 string, since int64) (int, error) {
	if subnet24 == "" {
		return 0, nil
	}
	var n int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT address) FROM claims
		WHERE txid IS NOT NULL AND subnet24 = ? AND created_at > ?
	`, subnet24, since).Scan(&n)
	return n, err
}

func (s *Store) DistinctAddressesInASN(ctx context.Context, asn uint32, since int64) (int, error) {
	if asn == 0 {
		return 0, nil
	}
	var n int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT address) FROM claims
		WHERE txid IS NOT NULL AND asn = ? AND created_at > ?
	`, asn, since).Scan(&n)
	return n, err
}

func (s *Store) SuccessfulClaimsSince(ctx context.Context, since int64) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM claims WHERE txid IS NOT NULL AND created_at > ?`, since).Scan(&n)
	return n, err
}

func (s *Store) HasPriorClaimFor(ctx context.Context, address, ipKey string, asn uint32) (addrSeen, ipSeen, asnSeen bool, err error) {
	var c int
	if address != "" {
		if err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM claims WHERE address = ? AND txid IS NOT NULL`, address).Scan(&c); err != nil {
			return
		}
		addrSeen = c > 0
	}
	if ipKey != "" {
		if err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM claims WHERE ip_key = ? AND txid IS NOT NULL`, ipKey).Scan(&c); err != nil {
			return
		}
		ipSeen = c > 0
	}
	if asn > 0 {
		if err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM claims WHERE asn = ? AND txid IS NOT NULL`, asn).Scan(&c); err != nil {
			return
		}
		asnSeen = c > 0
	}
	return
}

func (s *Store) WalletCleanClaims(ctx context.Context, walletID string) (int, error) {
	if walletID == "" {
		return 0, nil
	}
	var n int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM claims
		WHERE txid IS NOT NULL AND (wallet_id = ? OR address = ?)
	`, walletID, walletID).Scan(&n)
	return n, err
}

// --- Volume Tracking (>100 /api/* hits in 6h) ---

// IncrementAPIHit records one /api/* hit for ipKey and returns the total hits
// for ipKey in the trailing 6 hours.
func (s *Store) IncrementAPIHit(ctx context.Context, ipKey string, now int64) (int, error) {
	if ipKey == "" {
		return 0, nil
	}
	bucket := now / 60
	sinceBucket := bucket - 360 // 6h = 360 minutes
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO api_hits (ip_key, bucket_min, hits) VALUES (?, ?, 1)
		ON CONFLICT(ip_key, bucket_min) DO UPDATE SET hits = api_hits.hits + 1
	`, ipKey, bucket)
	if err != nil {
		return 0, err
	}
	var total int
	err = s.db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(hits), 0) FROM api_hits WHERE ip_key = ? AND bucket_min >= ?
	`, ipKey, sinceBucket).Scan(&total)
	return total, err
}

// --- IP & ASN Intel Cache ---

type IPIntel struct {
	IP          string
	CountryCode string
	Country     string
	ASN         uint32
	ASName      string
	Hosting     bool
	Proxy       bool
	Domain      string
	LookedAt    int64
}

func (s *Store) GetIPIntel(ctx context.Context, ip string, now, ttl int64) (IPIntel, bool) {
	var out IPIntel
	var hosting, proxy int
	err := s.db.QueryRowContext(ctx, `
		SELECT ip, country_code, country, asn, as_name, hosting, proxy, domain, looked_at
		FROM ip_intel_cache WHERE ip = ?
	`, ip).Scan(&out.IP, &out.CountryCode, &out.Country, &out.ASN, &out.ASName, &hosting, &proxy, &out.Domain, &out.LookedAt)
	if err != nil {
		return IPIntel{}, false
	}
	if now-out.LookedAt >= ttl {
		return IPIntel{}, false
	}
	out.Hosting = hosting == 1
	out.Proxy = proxy == 1
	return out, true
}

func (s *Store) SetIPIntel(ctx context.Context, intel IPIntel) {
	h, p := 0, 0
	if intel.Hosting {
		h = 1
	}
	if intel.Proxy {
		p = 1
	}
	_, _ = s.db.ExecContext(ctx, `
		INSERT INTO ip_intel_cache (ip, country_code, country, asn, as_name, hosting, proxy, domain, looked_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(ip) DO UPDATE SET
			country_code = excluded.country_code,
			country = excluded.country,
			asn = excluded.asn,
			as_name = excluded.as_name,
			hosting = excluded.hosting,
			proxy = excluded.proxy,
			domain = excluded.domain,
			looked_at = excluded.looked_at
	`, intel.IP, intel.CountryCode, intel.Country, intel.ASN, intel.ASName, h, p, intel.Domain, intel.LookedAt)
}

type ASNIntel struct {
	ASN            uint32
	ASName         string
	AllocYear      int
	CymruCheckedAt int64
	GeoUsageType   string
	GeoProxyType   string
	GeoBad         bool
	GeoCheckedAt   int64
	UpdatedAt      int64
}

func (s *Store) GetASNIntel(ctx context.Context, asn uint32) (ASNIntel, bool) {
	var out ASNIntel
	var geoBad int
	err := s.db.QueryRowContext(ctx, `
		SELECT asn, as_name, alloc_year, cymru_checked_at, geo_usage_type, geo_proxy_type, geo_bad, geo_checked_at, updated_at
		FROM asn_intel_cache WHERE asn = ?
	`, asn).Scan(&out.ASN, &out.ASName, &out.AllocYear, &out.CymruCheckedAt, &out.GeoUsageType, &out.GeoProxyType, &geoBad, &out.GeoCheckedAt, &out.UpdatedAt)
	if err != nil {
		return ASNIntel{}, false
	}
	out.GeoBad = geoBad == 1
	return out, true
}

func (s *Store) UpsertASNIntel(ctx context.Context, info ASNIntel) {
	gb := 0
	if info.GeoBad {
		gb = 1
	}
	_, _ = s.db.ExecContext(ctx, `
		INSERT INTO asn_intel_cache (asn, as_name, alloc_year, cymru_checked_at, geo_usage_type, geo_proxy_type, geo_bad, geo_checked_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(asn) DO UPDATE SET
			as_name = CASE WHEN excluded.as_name != '' THEN excluded.as_name ELSE asn_intel_cache.as_name END,
			alloc_year = CASE WHEN excluded.alloc_year > 0 THEN excluded.alloc_year ELSE asn_intel_cache.alloc_year END,
			cymru_checked_at = CASE WHEN excluded.cymru_checked_at > 0 THEN excluded.cymru_checked_at ELSE asn_intel_cache.cymru_checked_at END,
			geo_usage_type = CASE WHEN excluded.geo_checked_at > 0 THEN excluded.geo_usage_type ELSE asn_intel_cache.geo_usage_type END,
			geo_proxy_type = CASE WHEN excluded.geo_checked_at > 0 THEN excluded.geo_proxy_type ELSE asn_intel_cache.geo_proxy_type END,
			geo_bad = CASE WHEN excluded.geo_checked_at > 0 THEN excluded.geo_bad ELSE asn_intel_cache.geo_bad END,
			geo_checked_at = CASE WHEN excluded.geo_checked_at > 0 THEN excluded.geo_checked_at ELSE asn_intel_cache.geo_checked_at END,
			updated_at = excluded.updated_at
	`, info.ASN, info.ASName, info.AllocYear, info.CymruCheckedAt, info.GeoUsageType, info.GeoProxyType, gb, info.GeoCheckedAt, info.UpdatedAt)
}

// --- Banned ASNs & TTL Auto-Bans ---

type BannedASN struct {
	ASN       uint32 `json:"asn"`
	Reason    string `json:"reason"`
	Source    string `json:"source"`
	CreatedAt int64  `json:"createdAt"`
	ExpiresAt int64  `json:"expiresAt"`
}

func (s *Store) IsASNBanned(ctx context.Context, asn uint32, now int64) (BannedASN, bool) {
	if asn == 0 {
		return BannedASN{}, false
	}
	var b BannedASN
	err := s.db.QueryRowContext(ctx, `
		SELECT asn, reason, source, created_at, expires_at
		FROM banned_asns WHERE asn = ?
	`, asn).Scan(&b.ASN, &b.Reason, &b.Source, &b.CreatedAt, &b.ExpiresAt)
	if err != nil {
		return BannedASN{}, false
	}
	if b.ExpiresAt > 0 && b.ExpiresAt <= now {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM banned_asns WHERE asn = ?`, asn)
		return BannedASN{}, false
	}
	return b, true
}

func (s *Store) UpsertBannedASN(ctx context.Context, asn uint32, reason, source string, now, ttlSec int64) {
	if asn == 0 {
		return
	}
	var exp int64
	if ttlSec > 0 {
		exp = now + ttlSec
	}
	_, _ = s.db.ExecContext(ctx, `
		INSERT INTO banned_asns (asn, reason, source, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(asn) DO UPDATE SET
			reason = excluded.reason,
			source = excluded.source,
			expires_at = excluded.expires_at
	`, asn, reason, source, now, exp)
}

func (s *Store) ListBannedASNs(ctx context.Context, now int64, limit int) ([]BannedASN, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT asn, reason, source, created_at, expires_at
		FROM banned_asns
		WHERE expires_at = 0 OR expires_at > ?
		ORDER BY created_at DESC
		LIMIT ?
	`, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]BannedASN, 0)
	for rows.Next() {
		var b BannedASN
		if err := rows.Scan(&b.ASN, &b.Reason, &b.Source, &b.CreatedAt, &b.ExpiresAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

type AutoBan struct {
	ID        int64  `json:"id"`
	Kind      string `json:"kind"` // "ip" | "address"
	Value     string `json:"value"`
	Reason    string `json:"reason"`
	Source    string `json:"source"`
	CreatedAt int64  `json:"createdAt"`
	ExpiresAt int64  `json:"expiresAt"`
}

func (s *Store) ActiveAutoBan(ctx context.Context, kind, value string, now int64) (AutoBan, bool) {
	if value == "" {
		return AutoBan{}, false
	}
	var b AutoBan
	err := s.db.QueryRowContext(ctx, `
		SELECT id, kind, value, reason, source, created_at, expires_at
		FROM autobans WHERE kind = ? AND value = ?
	`, kind, value).Scan(&b.ID, &b.Kind, &b.Value, &b.Reason, &b.Source, &b.CreatedAt, &b.ExpiresAt)
	if err != nil {
		return AutoBan{}, false
	}
	if b.ExpiresAt > 0 && b.ExpiresAt <= now {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM autobans WHERE id = ?`, b.ID)
		return AutoBan{}, false
	}
	return b, true
}

func (s *Store) UpsertAutoBan(ctx context.Context, kind, value, reason, source string, now, ttlSec int64) {
	if value == "" {
		return
	}
	var exp int64
	if ttlSec > 0 {
		exp = now + ttlSec
	}
	_, _ = s.db.ExecContext(ctx, `
		INSERT INTO autobans (kind, value, reason, source, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(kind, value) DO UPDATE SET
			reason = excluded.reason,
			source = excluded.source,
			created_at = excluded.created_at,
			expires_at = excluded.expires_at
	`, kind, value, reason, source, now, exp)
}

func (s *Store) ListAutoBans(ctx context.Context, now int64, limit int) ([]AutoBan, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, kind, value, reason, source, created_at, expires_at
		FROM autobans
		WHERE expires_at = 0 OR expires_at > ?
		ORDER BY created_at DESC
		LIMIT ?
	`, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AutoBan, 0)
	for rows.Next() {
		var b AutoBan
		if err := rows.Scan(&b.ID, &b.Kind, &b.Value, &b.Reason, &b.Source, &b.CreatedAt, &b.ExpiresAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// --- Intel Quota (e.g. geolocation.com 150/day cap) ---

func (s *Store) TryConsumeIntelQuota(ctx context.Context, source string, now int64, limit int) (int, bool) {
	if limit <= 0 {
		return 0, false
	}
	day := time.Unix(now, 0).UTC().Format("2006-01-02")
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false
	}
	defer tx.Rollback()

	var used int
	err = tx.QueryRowContext(ctx, `SELECT used FROM intel_quota WHERE source = ? AND day_utc = ?`, source, day).Scan(&used)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, false
	}
	if used >= limit {
		return used, false
	}
	used++
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO intel_quota (source, day_utc, used) VALUES (?, ?, 1)
		ON CONFLICT(source, day_utc) DO UPDATE SET used = intel_quota.used + 1
	`, source, day); err != nil {
		return 0, false
	}
	if err := tx.Commit(); err != nil {
		return 0, false
	}
	return used, true
}

func (s *Store) GetIntelQuotaUsed(ctx context.Context, source string, now int64) int {
	day := time.Unix(now, 0).UTC().Format("2006-01-02")
	var used int
	_ = s.db.QueryRowContext(ctx, `SELECT used FROM intel_quota WHERE source = ? AND day_utc = ?`, source, day).Scan(&used)
	return used
}

// --- Anti-Bot Audit Events (enforce blocks + shadow would_block) ---

type AntibotEvent struct {
	ID        int64  `json:"id"`
	CreatedAt int64  `json:"createdAt"`
	IP        string `json:"ip"`
	IPKey     string `json:"ipKey"`
	Address   string `json:"address"`
	ASN       uint32 `json:"asn"`
	Tier      string `json:"tier"`
	Action    string `json:"action"` // "deny" | "would_block" | "probation" | "circuit_breaker"
	Reason    string `json:"reason"`
	RiskScore int    `json:"riskScore"`
}

func (s *Store) RecordAntibotEvent(ctx context.Context, ev AntibotEvent) {
	_, _ = s.db.ExecContext(ctx, `
		INSERT INTO antibot_events (created_at, ip, ip_key, address, asn, tier, action, reason, risk_score)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, ev.CreatedAt, ev.IP, ev.IPKey, ev.Address, ev.ASN, ev.Tier, ev.Action, ev.Reason, ev.RiskScore)
}

func (s *Store) RecentAntibotEvents(ctx context.Context, limit int) ([]AntibotEvent, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, created_at, ip, ip_key, address, asn, tier, action, reason, risk_score
		FROM antibot_events
		ORDER BY created_at DESC, id DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AntibotEvent, 0)
	for rows.Next() {
		var ev AntibotEvent
		if err := rows.Scan(&ev.ID, &ev.CreatedAt, &ev.IP, &ev.IPKey, &ev.Address, &ev.ASN, &ev.Tier, &ev.Action, &ev.Reason, &ev.RiskScore); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

func (s *Store) AntibotEventSummary(ctx context.Context, since int64) (denies, wouldBlocks, probations int, err error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT action, COUNT(*) FROM antibot_events WHERE created_at > ? GROUP BY action
	`, since)
	if err != nil {
		return 0, 0, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var action string
		var cnt int
		if err := rows.Scan(&action, &cnt); err != nil {
			return 0, 0, 0, err
		}
		switch action {
		case "deny":
			denies = cnt
		case "would_block":
			wouldBlocks = cnt
		case "probation":
			probations = cnt
		}
	}
	return denies, wouldBlocks, probations, rows.Err()
}

// --- Single-use Claim Ticket Replay Guard ---

func (s *Store) ConsumeTicketNonce(ctx context.Context, nonce string, expiresAt int64) bool {
	res, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO used_tickets (nonce, expires_at) VALUES (?, ?)`, nonce, expiresAt)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n == 1
}
