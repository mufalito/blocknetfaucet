package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

const (
	AdminSessionTTL int64 = 86400
	UserSessionTTL  int64 = 30 * 86400
	LoginWindowSec  int64 = 900
	MaxLoginFails   int   = 5
	GeoCacheTTL     int64 = 86400
)

// Store wraps SQLite persistence with safe concurrency, idempotent migrations,
// and bulk queries.
type Store struct {
	db *sql.DB
}

// Open opens (or creates) the SQLite database at dbPath, configures WAL mode
// and pragmas, and applies idempotent schema migrations (including upgrading
// legacy faucet.db files that were missing approved_at / amount_atomic).
func Open(dbPath string) (*Store, error) {
	if dbPath != ":memory:" && !strings.HasPrefix(dbPath, "file:") {
		if dir := filepath.Dir(dbPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("create db dir: %w", err)
			}
		}
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Single open connection eliminates SQLITE_BUSY write contention in SQLite
	// while keeping in-memory databases (:memory:) persistent across queries.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	pragmas := []string{
		"PRAGMA journal_mode = WAL;",
		"PRAGMA synchronous = NORMAL;",
		"PRAGMA busy_timeout = 5000;",
		"PRAGMA foreign_keys = ON;",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("pragma %q: %w", p, err)
		}
	}

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return s, nil
}

// Close closes the underlying SQLite connection.
func (s *Store) Close() error {
	return s.db.Close()
}

// Ping verifies database connectivity.
func (s *Store) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

func (s *Store) migrate() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS admin_sessions (
			token TEXT PRIMARY KEY NOT NULL,
			created_at INTEGER NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS banners (
			id INTEGER PRIMARY KEY AUTOINCREMENT NOT NULL,
			title TEXT NOT NULL,
			image_url TEXT NOT NULL,
			link_url TEXT NOT NULL,
			active INTEGER NOT NULL DEFAULT 1,
			created_at INTEGER NOT NULL,
			width INTEGER,
			height INTEGER,
			slot TEXT NOT NULL DEFAULT 'auto'
		);`,
		`CREATE TABLE IF NOT EXISTS bans (
			id INTEGER PRIMARY KEY AUTOINCREMENT NOT NULL,
			kind TEXT NOT NULL,
			value TEXT NOT NULL,
			reason TEXT,
			created_at INTEGER NOT NULL
		);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_bans_kind_value ON bans (kind, value);`,
		`CREATE TABLE IF NOT EXISTS claims (
			id INTEGER PRIMARY KEY AUTOINCREMENT NOT NULL,
			address TEXT NOT NULL,
			amount_atomic INTEGER NOT NULL,
			txid TEXT,
			error TEXT,
			created_at INTEGER NOT NULL,
			ip TEXT
		);`,
		`CREATE INDEX IF NOT EXISTS idx_claims_address_time ON claims (address, created_at);`,
		`CREATE INDEX IF NOT EXISTS idx_claims_ip_time ON claims (ip, created_at);`,
		`CREATE INDEX IF NOT EXISTS idx_claims_created_at ON claims (created_at);`,
		`CREATE TABLE IF NOT EXISTS geo_cache (
			ip TEXT PRIMARY KEY NOT NULL,
			country TEXT NOT NULL,
			looked_at INTEGER NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS login_fails (
			ip TEXT PRIMARY KEY NOT NULL,
			fails INTEGER NOT NULL,
			window_start INTEGER NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS ref_codes (
			code TEXT PRIMARY KEY NOT NULL,
			address TEXT NOT NULL,
			created_at INTEGER NOT NULL
		);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_ref_codes_address ON ref_codes (address);`,
		`CREATE TABLE IF NOT EXISTS referrals (
			id INTEGER PRIMARY KEY AUTOINCREMENT NOT NULL,
			referrer TEXT NOT NULL,
			referee TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			approved_at INTEGER
		);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_referrals_referee ON referrals (referee);`,
		`CREATE INDEX IF NOT EXISTS idx_referrals_referrer ON referrals (referrer);`,
		`CREATE TABLE IF NOT EXISTS referral_payouts (
			id INTEGER PRIMARY KEY AUTOINCREMENT NOT NULL,
			referrer TEXT NOT NULL,
			referee TEXT NOT NULL,
			paid_at INTEGER NOT NULL,
			txid TEXT NOT NULL,
			amount_atomic INTEGER
		);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_referral_payouts_referee ON referral_payouts (referee);`,
		`CREATE INDEX IF NOT EXISTS idx_referral_payouts_referrer ON referral_payouts (referrer);`,
		`CREATE TABLE IF NOT EXISTS settings (
			key TEXT PRIMARY KEY NOT NULL,
			value TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS user_sessions (
			token TEXT PRIMARY KEY NOT NULL,
			address TEXT NOT NULL,
			created_at INTEGER NOT NULL
		);`,
	}

	for _, stmt := range stmts {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("exec %s: %w", stmt[:minInt(len(stmt), 48)], err)
		}
	}

	// Safely upgrade legacy databases created from drizzle/0000 + 0001 that
	// lacked the unmigrated columns from schema.ts.
	if err := s.ensureColumn("referrals", "approved_at", "INTEGER"); err != nil {
		return err
	}
	if err := s.ensureColumn("referral_payouts", "amount_atomic", "INTEGER"); err != nil {
		return err
	}
	return s.migrateAntibot()
}

func (s *Store) ensureColumn(table, col, colDef string) error {
	rows, err := s.db.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return err
	}
	defer rows.Close()

	found := false
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return err
		}
		if name == col {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !found {
		_, err = s.db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, col, colDef))
		return err
	}
	return nil
}

// Seed inserts default settings idempotently without overwriting operator edits.
func (s *Store) Seed(amountBNTSeed string) error {
	return s.SeedWithOptions(amountBNTSeed, "5", false)
}

// SeedWithOptions seeds production defaults idempotently without overwriting operator edits.
func (s *Store) SeedWithOptions(amountBNTSeed, hourlyCapBNT string, requireSigned bool) error {
	if amountBNTSeed == "" {
		amountBNTSeed = "0.1"
	}
	if hourlyCapBNT == "" {
		hourlyCapBNT = "5"
	}
	reqSignedVal := "0"
	if requireSigned {
		reqSignedVal = "1"
	}
	defaults := [][2]string{
		{"amount_bnt", amountBNTSeed},
		{"cooldown_hours", "1"},
		{"daily_cap_bnt", "30"},
		{"hourly_cap_bnt", hourlyCapBNT},
		{"blocked_countries", "BG,RU,VN,JP,BR,HK,HU,GB,PH,SG,NL,MY"},
		{"donation_address", ""},
		{"referral_min_claims", "2"},
		{"referral_min_span_hours", "48"},
		{"referral_auto_approve", "0"},
		{"referral_reward_bnt", "0.02"},
		{"require_signed_claim", reqSignedVal},
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmt, err := tx.Prepare(`INSERT OR IGNORE INTO settings (key, value) VALUES (?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, kv := range defaults {
		if _, err := stmt.Exec(kv[0], kv[1]); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// CleanupExpired purges expired sessions, stale login lockout rows, and expired
// geo cache entries. Safe to call periodically from a background goroutine.
func (s *Store) CleanupExpired(ctx context.Context, now int64) error {
	queries := []struct {
		q    string
		args []any
	}{
		{`DELETE FROM admin_sessions WHERE created_at < ?`, []any{now - AdminSessionTTL}},
		{`DELETE FROM user_sessions WHERE created_at < ?`, []any{now - UserSessionTTL}},
		{`DELETE FROM login_fails WHERE window_start < ?`, []any{now - LoginWindowSec}},
		{`DELETE FROM geo_cache WHERE looked_at < ?`, []any{now - GeoCacheTTL}},
	}
	for _, item := range queries {
		if _, err := s.db.ExecContext(ctx, item.q, item.args...); err != nil {
			return err
		}
	}
	return s.cleanupAntibot(ctx, now)
}

// --- Settings ---

func (s *Store) GetSettings(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT key, value FROM settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]string, 12)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// UpdateSettings atomically upserts all provided settings in a single transaction.
func (s *Store) UpdateSettings(ctx context.Context, updates map[string]string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, `INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for k, v := range updates {
		if _, err := stmt.ExecContext(ctx, k, v); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// --- Sessions (hashed at rest with SHA-256) ---

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func randomToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

func (s *Store) MintAdminToken(ctx context.Context, now int64) (string, error) {
	tok, err := randomToken()
	if err != nil {
		return "", err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO admin_sessions (token, created_at) VALUES (?, ?)`, hashToken(tok), now)
	if err != nil {
		return "", err
	}
	return tok, nil
}

func (s *Store) AdminTokenValid(ctx context.Context, token string, now int64) bool {
	if token == "" {
		return false
	}
	var createdAt int64
	err := s.db.QueryRowContext(ctx, `SELECT created_at FROM admin_sessions WHERE token = ?`, hashToken(token)).Scan(&createdAt)
	if err != nil {
		return false
	}
	if now-createdAt > AdminSessionTTL {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM admin_sessions WHERE created_at < ?`, now-AdminSessionTTL)
		return false
	}
	return true
}

func (s *Store) DestroyAdminToken(ctx context.Context, token string) {
	if token == "" {
		return
	}
	_, _ = s.db.ExecContext(ctx, `DELETE FROM admin_sessions WHERE token = ?`, hashToken(token))
}

func (s *Store) MintUserSession(ctx context.Context, address string, now int64) (string, error) {
	tok, err := randomToken()
	if err != nil {
		return "", err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO user_sessions (token, address, created_at) VALUES (?, ?, ?)`, hashToken(tok), address, now)
	if err != nil {
		return "", err
	}
	return tok, nil
}

func (s *Store) UserAddressFor(ctx context.Context, token string, now int64) string {
	if token == "" {
		return ""
	}
	var addr string
	var createdAt int64
	err := s.db.QueryRowContext(ctx, `SELECT address, created_at FROM user_sessions WHERE token = ?`, hashToken(token)).Scan(&addr, &createdAt)
	if err != nil {
		return ""
	}
	if now-createdAt > UserSessionTTL {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM user_sessions WHERE created_at < ?`, now-UserSessionTTL)
		return ""
	}
	return addr
}

func (s *Store) DestroyUserToken(ctx context.Context, token string) {
	if token == "" {
		return
	}
	_, _ = s.db.ExecContext(ctx, `DELETE FROM user_sessions WHERE token = ?`, hashToken(token))
}

// --- Lockout (atomic SQLite upsert) ---

func (s *Store) IsLockedOut(ctx context.Context, ip string, now int64) bool {
	var fails int
	var windowStart int64
	err := s.db.QueryRowContext(ctx, `SELECT fails, window_start FROM login_fails WHERE ip = ?`, ip).Scan(&fails, &windowStart)
	if err != nil {
		return false
	}
	return fails >= MaxLoginFails && now-windowStart < LoginWindowSec
}

func (s *Store) RecordLoginFail(ctx context.Context, ip string, now int64) {
	_, _ = s.db.ExecContext(ctx, `
		INSERT INTO login_fails (ip, fails, window_start) VALUES (?, 1, ?)
		ON CONFLICT(ip) DO UPDATE SET
			fails = CASE WHEN ? - login_fails.window_start < ? THEN login_fails.fails + 1 ELSE 1 END,
			window_start = CASE WHEN ? - login_fails.window_start < ? THEN login_fails.window_start ELSE ? END
	`, ip, now, now, LoginWindowSec, now, LoginWindowSec, now)
}

func (s *Store) ClearLoginFails(ctx context.Context, ip string) {
	_, _ = s.db.ExecContext(ctx, `DELETE FROM login_fails WHERE ip = ?`, ip)
}

// --- Geo Cache ---

func (s *Store) GetGeoCache(ctx context.Context, ip string, now int64) (string, bool) {
	var country string
	var lookedAt int64
	err := s.db.QueryRowContext(ctx, `SELECT country, looked_at FROM geo_cache WHERE ip = ?`, ip).Scan(&country, &lookedAt)
	if err != nil {
		return "", false
	}
	if now-lookedAt >= GeoCacheTTL {
		return "", false
	}
	return country, true
}

func (s *Store) SetGeoCache(ctx context.Context, ip, country string, now int64) {
	_, _ = s.db.ExecContext(ctx, `
		INSERT INTO geo_cache (ip, country, looked_at) VALUES (?, ?, ?)
		ON CONFLICT(ip) DO UPDATE SET country = excluded.country, looked_at = excluded.looked_at
	`, ip, country, now)
}

// --- Bans ---

type Ban struct {
	ID        int64
	Kind      string
	Value     string
	Reason    string
	CreatedAt int64
}

func (s *Store) IsBanned(ctx context.Context, kind, value string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM bans WHERE kind = ? AND value = ? LIMIT 1`, kind, value).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (s *Store) ListBans(ctx context.Context) ([]Ban, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, kind, value, COALESCE(reason, ''), created_at FROM bans ORDER BY created_at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Ban
	for rows.Next() {
		var b Ban
		if err := rows.Scan(&b.ID, &b.Kind, &b.Value, &b.Reason, &b.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *Store) AddBan(ctx context.Context, kind, value, reason string, now int64) error {
	var reasonArg any
	if reason != "" {
		reasonArg = reason
	}
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO bans (kind, value, reason, created_at) VALUES (?, ?, ?, ?)`, kind, value, reasonArg, now)
	return err
}

func (s *Store) DeleteBan(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM bans WHERE id = ?`, id)
	return err
}

// --- Banners ---

type Banner struct {
	ID        int64
	Title     string
	ImageURL  string
	LinkURL   string
	Active    bool
	CreatedAt int64
	Width     *int
	Height    *int
	Slot      string
}

func (s *Store) ListBanners(ctx context.Context, activeOnly bool) ([]Banner, error) {
	q := `SELECT id, title, image_url, link_url, active, created_at, width, height, slot FROM banners`
	if activeOnly {
		q += ` WHERE active = 1 ORDER BY id ASC`
	} else {
		q += ` ORDER BY id DESC`
	}
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Banner
	for rows.Next() {
		var b Banner
		var active int
		var w, h sql.NullInt64
		if err := rows.Scan(&b.ID, &b.Title, &b.ImageURL, &b.LinkURL, &active, &b.CreatedAt, &w, &h, &b.Slot); err != nil {
			return nil, err
		}
		b.Active = active == 1
		if w.Valid {
			v := int(w.Int64)
			b.Width = &v
		}
		if h.Valid {
			v := int(h.Int64)
			b.Height = &v
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *Store) GetBannerImageURL(ctx context.Context, id int64) (string, bool, error) {
	var url string
	err := s.db.QueryRowContext(ctx, `SELECT image_url FROM banners WHERE id = ?`, id).Scan(&url)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return url, true, nil
}

func (s *Store) InsertBanner(ctx context.Context, title, imageURL, linkURL, slot string, width, height *int, now int64) error {
	var wArg, hArg any
	if width != nil {
		wArg = *width
	}
	if height != nil {
		hArg = *height
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO banners (title, image_url, link_url, active, created_at, width, height, slot)
		VALUES (?, ?, ?, 1, ?, ?, ?, ?)
	`, title, imageURL, linkURL, now, wArg, hArg, slot)
	return err
}

func (s *Store) UpdateBannerSlot(ctx context.Context, id int64, slot string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE banners SET slot = ? WHERE id = ?`, slot, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func (s *Store) ToggleBanner(ctx context.Context, id int64) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE banners SET active = 1 - active WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func (s *Store) DeleteBanner(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM banners WHERE id = ?`, id)
	return err
}

// --- Claims ---

type Claim struct {
	ID           int64
	Address      string
	AmountAtomic int64
	Txid         string
	Error        string
	CreatedAt    int64
	IP           string
}

type ClaimStats struct {
	Claims  int
	FirstAt int64
	LastAt  int64
	IPs     []string
}

func (s *Store) RecordClaim(ctx context.Context, address string, amountAtomic int64, txid, errMsg, ip string, now int64) error {
	var txArg, errArg, ipArg any
	if txid != "" {
		txArg = txid
	}
	if errMsg != "" {
		errArg = errMsg
	}
	if ip != "" {
		ipArg = ip
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO claims (address, amount_atomic, txid, error, created_at, ip)
		VALUES (?, ?, ?, ?, ?, ?)
	`, address, amountAtomic, txArg, errArg, now, ipArg)
	return err
}

func (s *Store) LastSuccessfulClaimByAddress(ctx context.Context, address string) (int64, bool, error) {
	var last sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT MAX(created_at) FROM claims WHERE address = ? AND txid IS NOT NULL`, address).Scan(&last)
	if err != nil {
		return 0, false, err
	}
	return last.Int64, last.Valid, nil
}

func (s *Store) LastSuccessfulClaimByIP(ctx context.Context, ip string) (int64, bool, error) {
	var last sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT MAX(created_at) FROM claims WHERE ip = ? AND txid IS NOT NULL`, ip).Scan(&last)
	if err != nil {
		return 0, false, err
	}
	return last.Int64, last.Valid, nil
}

func (s *Store) DailySpentAtomic(ctx context.Context, since int64) (int64, int, error) {
	var count int
	var sum int64
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(SUM(amount_atomic), 0)
		FROM claims
		WHERE txid IS NOT NULL AND created_at > ?
	`, since).Scan(&count, &sum)
	return sum, count, err
}

func (s *Store) TotalSuccessfulClaims(ctx context.Context) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM claims WHERE txid IS NOT NULL`).Scan(&count)
	return count, err
}

func (s *Store) RecentSuccessfulClaims(ctx context.Context, limit int) ([]Claim, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, address, amount_atomic, COALESCE(txid, ''), COALESCE(error, ''), created_at, COALESCE(ip, '')
		FROM claims
		WHERE txid IS NOT NULL
		ORDER BY created_at DESC, id DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanClaims(rows)
}

func (s *Store) RecentAllClaims(ctx context.Context, limit int) ([]Claim, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, address, amount_atomic, COALESCE(txid, ''), COALESCE(error, ''), created_at, COALESCE(ip, '')
		FROM claims
		ORDER BY created_at DESC, id DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanClaims(rows)
}

func (s *Store) ClaimsByAddress(ctx context.Context, address string) ([]Claim, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, address, amount_atomic, COALESCE(txid, ''), COALESCE(error, ''), created_at, COALESCE(ip, '')
		FROM claims
		WHERE address = ?
		ORDER BY created_at DESC, id DESC
	`, address)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanClaims(rows)
}

func (s *Store) AddressClaimTotals(ctx context.Context, address string) (count int, sumAtomic int64, lastAt int64, hasLast bool, err error) {
	var last sql.NullInt64
	err = s.db.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(SUM(amount_atomic), 0), MAX(created_at)
		FROM claims
		WHERE address = ? AND txid IS NOT NULL
	`, address).Scan(&count, &sumAtomic, &last)
	return count, sumAtomic, last.Int64, last.Valid, err
}

// BulkClaimStats loads aggregated claim stats and distinct IPs for all
// addresses in 2 constant-time queries (eliminating N+1 queries in referral reports).
func (s *Store) BulkClaimStats(ctx context.Context, addresses []string) (map[string]ClaimStats, error) {
	out := make(map[string]ClaimStats, len(addresses))
	if len(addresses) == 0 {
		return out, nil
	}
	// Deduplicate addresses
	seen := make(map[string]struct{}, len(addresses))
	uniq := make([]any, 0, len(addresses))
	for _, a := range addresses {
		if _, ok := seen[a]; !ok {
			seen[a] = struct{}{}
			uniq = append(uniq, a)
			out[a] = ClaimStats{IPs: []string{}}
		}
	}

	placeholders := strings.TrimRight(strings.Repeat("?,", len(uniq)), ",")

	// Query 1: count, min(created_at), max(created_at) per address.
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT address, COUNT(*), COALESCE(MIN(created_at), 0), COALESCE(MAX(created_at), 0)
		FROM claims
		WHERE txid IS NOT NULL AND address IN (%s)
		GROUP BY address
	`, placeholders), uniq...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var addr string
		var st ClaimStats
		if err := rows.Scan(&addr, &st.Claims, &st.FirstAt, &st.LastAt); err != nil {
			rows.Close()
			return nil, err
		}
		st.IPs = []string{}
		out[addr] = st
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Query 2: distinct non-empty IPs per address.
	ipRows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT DISTINCT address, ip
		FROM claims
		WHERE txid IS NOT NULL AND ip IS NOT NULL AND ip != '' AND address IN (%s)
	`, placeholders), uniq...)
	if err != nil {
		return nil, err
	}
	for ipRows.Next() {
		var addr, ip string
		if err := ipRows.Scan(&addr, &ip); err != nil {
			ipRows.Close()
			return nil, err
		}
		st := out[addr]
		st.IPs = append(st.IPs, ip)
		out[addr] = st
	}
	ipRows.Close()
	return out, ipRows.Err()
}

// StatsQualified reports whether claim stats meet the qualification thresholds.
func StatsQualified(st ClaimStats, minClaims int, minSpanSec int64, now int64) bool {
	return st.Claims >= minClaims && st.FirstAt > 0 && now-st.FirstAt >= minSpanSec
}

func scanClaims(rows *sql.Rows) ([]Claim, error) {
	var out []Claim
	for rows.Next() {
		var c Claim
		if err := rows.Scan(&c.ID, &c.Address, &c.AmountAtomic, &c.Txid, &c.Error, &c.CreatedAt, &c.IP); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// --- Referrals & Codes ---

type Referral struct {
	ID         int64
	Referrer   string
	Referee    string
	CreatedAt  int64
	ApprovedAt *int64
}

type ReferralPayout struct {
	ID           int64
	Referrer     string
	Referee      string
	PaidAt       int64
	Txid         string
	AmountAtomic *int64
}

func (s *Store) GetOrMintRefCode(ctx context.Context, address string, now int64) (string, error) {
	var code string
	err := s.db.QueryRowContext(ctx, `SELECT code FROM ref_codes WHERE address = ?`, address).Scan(&code)
	if err == nil {
		return code, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	for attempt := 0; attempt < 5; attempt++ {
		var b [5]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", err
		}
		cand := hex.EncodeToString(b[:])
		if _, err := s.db.ExecContext(ctx, `INSERT INTO ref_codes (code, address, created_at) VALUES (?, ?, ?)`, cand, address, now); err == nil {
			return cand, nil
		}
		// Check if a concurrent request already inserted one for this address.
		if err := s.db.QueryRowContext(ctx, `SELECT code FROM ref_codes WHERE address = ?`, address).Scan(&code); err == nil {
			return code, nil
		}
	}
	return "", errors.New("could not mint referral code")
}

func (s *Store) AddressForRefCode(ctx context.Context, code string) (string, bool, error) {
	var addr string
	err := s.db.QueryRowContext(ctx, `SELECT address FROM ref_codes WHERE code = ?`, code).Scan(&addr)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return addr, true, nil
}

func (s *Store) AllRefCodes(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT address, code FROM ref_codes`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var addr, code string
		if err := rows.Scan(&addr, &code); err != nil {
			return nil, err
		}
		out[addr] = code
	}
	return out, rows.Err()
}

func (s *Store) RecordReferral(ctx context.Context, referrer, referee string, now int64) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT OR IGNORE INTO referrals (referrer, referee, created_at) VALUES (?, ?, ?)
	`, referrer, referee, now)
	return err
}

func (s *Store) ListAllReferrals(ctx context.Context) ([]Referral, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, referrer, referee, created_at, approved_at
		FROM referrals
		ORDER BY created_at ASC, id ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanReferrals(rows)
}

func (s *Store) ListReferralsByReferrer(ctx context.Context, referrer string) ([]Referral, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, referrer, referee, created_at, approved_at
		FROM referrals
		WHERE referrer = ?
		ORDER BY created_at DESC, id DESC
	`, referrer)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanReferrals(rows)
}

func scanReferrals(rows *sql.Rows) ([]Referral, error) {
	var out []Referral
	for rows.Next() {
		var r Referral
		var app sql.NullInt64
		if err := rows.Scan(&r.ID, &r.Referrer, &r.Referee, &r.CreatedAt, &app); err != nil {
			return nil, err
		}
		if app.Valid {
			v := app.Int64
			r.ApprovedAt = &v
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) SetReferralApproval(ctx context.Context, referee string, approvedAt *int64) (bool, error) {
	var arg any
	if approvedAt != nil {
		arg = *approvedAt
	}
	res, err := s.db.ExecContext(ctx, `UPDATE referrals SET approved_at = ? WHERE referee = ?`, arg, referee)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func (s *Store) AllReferralPayouts(ctx context.Context) (map[string]ReferralPayout, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, referrer, referee, paid_at, txid, amount_atomic FROM referral_payouts`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]ReferralPayout)
	for rows.Next() {
		var p ReferralPayout
		var amt sql.NullInt64
		if err := rows.Scan(&p.ID, &p.Referrer, &p.Referee, &p.PaidAt, &p.Txid, &amt); err != nil {
			return nil, err
		}
		if amt.Valid {
			v := amt.Int64
			p.AmountAtomic = &v
		}
		out[p.Referee] = p
	}
	return out, rows.Err()
}

func (s *Store) ReferralPayoutsByReferrer(ctx context.Context, referrer string) ([]ReferralPayout, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, referrer, referee, paid_at, txid, amount_atomic
		FROM referral_payouts
		WHERE referrer = ?
	`, referrer)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReferralPayout
	for rows.Next() {
		var p ReferralPayout
		var amt sql.NullInt64
		if err := rows.Scan(&p.ID, &p.Referrer, &p.Referee, &p.PaidAt, &p.Txid, &amt); err != nil {
			return nil, err
		}
		if amt.Valid {
			v := amt.Int64
			p.AmountAtomic = &v
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) RecordReferralPayouts(ctx context.Context, referrer string, referees []string, txid string, rewardAtomic int64, paidAt int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, `
		INSERT OR IGNORE INTO referral_payouts (referrer, referee, paid_at, txid, amount_atomic)
		VALUES (?, ?, ?, ?, ?)
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, ref := range referees {
		if _, err := stmt.ExecContext(ctx, referrer, ref, paidAt, txid, rewardAtomic); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
