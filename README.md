# Blocknet (BNT) Faucet — Go Edition

Pure-Go (`CGO_ENABLED=0`) rewrite of `mufalito/blocknetfaucet` with an in-process production anti-bot layer, atomic SQLite daily/hourly cap reservations, and full API/database compatibility with the existing `/data/faucet.db`.

## Key Features

- **Zero external anti-bot scripts or cron**: In-process daily/25-day refresh loops for:
  - `rezmoss/cloud-provider-ip-addresses` (33 providers via `<provider>/<provider>_ips_merged_v4.txt` and `_v6.txt`), collapsed into sorted disjoint ranges for $O(\log n)$ binary-search lookup.
  - `X4BNet/lists_vpn` (`output/{vpn,datacenter}/{ipv4,ipv6}.txt` CIDRs + `input/{vpn,datacenter}/ASN.txt`).
  - `ip-api.com/batch` with 24h SQLite per-IP and per-ASN caching.
  - Team Cymru DNS (`TXT AS<n>.asn.cymru.com` + origin ASN fallback — no `bgp.he.net` scraping), banning shell ASNs allocated `>= 2019` unless protected.
  - IP2Proxy `PX11 LITE` (`PX11_TOKEN` env var, 25-day refresh): `VPN`/`DCH` bans the ASN (unless protected), while `PUB`/`TOR`/`WEB`/`RES` bans only the single `/32` or IPv6 `/64` node.
  - *Note on `geolocation.com`*: The legacy `api.geolocation.com/ipgeo` tier was intentionally removed rather than shipping an unverified/dead endpoint.
- **Refresh safety gates & startup readiness**:
  - Rezmoss and X4BNet only swap in a new CIDR set if `>= 60%` of source files succeeded **and** `>= 5000` collapsed CIDRs were parsed; otherwise the last-good list is preserved and stale state is surfaced. X4BNet never swaps an empty CIDR set just because ASN lists succeeded.
  - Liveness (`/healthz`, always `200` if SQLite is reachable) is separated from payout readiness (`/readyz`). While `ANTIBOT_TIER_CIDR=enforce` and either CIDR list is empty or stale beyond 48h, `/api/drip` and `/readyz` return `503` while the site and `/healthz` stay up.
- **Exact production verdict order**:
  1. Hard exemptions (`38.51.244.0/24`, `2a0d:5940:112:119::/64`, `89.117.134.123/32`, private IPs).
  2. Never-ban tier-1/corporate ASNs (`174, 3356, 1299, 2914, 3257, 6461, 6453, 3491, 6939, 701, 7018, 3320, 5511, 1239, 714, 15169, 8075`) and exact production consumer-ISP regex allowlist.
  3. Collapsed CIDR lists, PX11, X4BNet ASNs, exact hosting regex, `ip-api` hosting/proxy flags, and Cymru `>= 2019` shell ASNs (downgrading single proxy nodes on protected/old consumer ASNs to `/32` or `/64` node-only bans).
  4. Volume auto-ban (`>100` `/api/*` hits in 6h per `/32` or `/64`), identity-graph velocity (`/24` and ASN distinct-address limits), single-use claim ticket + Turnstile `action`/`cData` binding, earned trust for returning signed-in wallets, and probation delay + re-verdict.
- **Atomic DB-transactional reservations**: Eliminates check-then-pay race conditions on daily cap (default `30 BNT`), hourly burst cap (`5 BNT`), per-address cooldown (`1h`), per-IP/`/64` cooldown (`1h`), and optional `REQUIRE_SIGNED_CLAIM` wallet-identity cooldown (mitigating Blocknet stealth-address rotation).
- **Loopback-only proxy trust**: `X-Forwarded-For` is honored **only** when the TCP socket peer is loopback (`127.0.0.1` / `::1`); non-loopback peers always use the socket peer address.

## Building & Testing

```bash
# Run Go vet + race-enabled unit & integration tests (fully mocked)
go vet ./...
go test -race -count=1 ./...

# Build static Go binary + React client
npm --prefix client install
npm --prefix client run build
CGO_ENABLED=0 go build -o faucet ./cmd/faucet
```

## Production Cutover & Deployment

Follow these steps when upgrading an existing `blocknetfaucet` Docker deployment (Cloudflare Tunnel → Caddy → `127.0.0.1:8097` + SQLite volume at `/data/faucet.db`):

### 1. Fix Volume Ownership Before First Start (`uid 10001`)

The legacy container ran as `root`, so existing `/data/faucet.db*` files inside the `faucet-data` volume are owned by `0:0`. The Go image runs unprivileged as user `faucet` (`uid 10001`, `gid 10001`). Fix ownership before starting the new container:

```bash
docker compose stop faucet
docker run --rm -v faucet-data:/data alpine:3.20 chown -R 10001:10001 /data
```

*(If using a bind mount instead of a named volume, run `sudo chown -R 10001:10001 /path/to/faucet-data`.)*

### 2. Expected One-Time Forced Re-Login

Session tokens (`admin_sessions` and `user_sessions`) are now stored as SHA-256 hashes at rest. Any pre-existing plaintext session rows from the legacy app will no longer match browser cookies — operators and signed-in wallets will simply sign in once after cutover. No claims, bans, banners, referrals, or settings are lost.

### 3. Shadow-First Rollout

1. Copy `.env.example` to `.env` and populate `PAYOUT_API_KEY`, `AUTH_API_KEY`, `ADMIN_PASSWORD`, `TURNSTILE_SITEKEY`, `TURNSTILE_SECRET`, and optionally `PX11_TOKEN` and `ALERT_WEBHOOK_URL`.
2. For a cautious cutover, start with new tiers in shadow mode:
   ```env
   ANTIBOT_TIER_CIDR=shadow
   ANTIBOT_TIER_ASN=shadow
   ANTIBOT_TIER_PX11=shadow
   ANTIBOT_TIER_VOLUME=shadow
   ANTIBOT_TIER_VELOCITY=shadow
   ANTIBOT_TIER_PROBATION=shadow
   ANTIBOT_TIER_TICKET=shadow
   TURNSTILE_BIND_CDATA=false
   ```
3. Start the stack and verify both feeds load and pass safety gates:
   ```bash
   docker compose up -d --build
   docker compose logs -f faucet | grep antibot
   curl -s http://127.0.0.1:8097/healthz | jq .
   curl -s http://127.0.0.1:8097/readyz | jq .
   ```
   Confirm `antibot: rezmoss loaded ... collapsed CIDRs` and `antibot: x4bnet loaded ... collapsed CIDRs, ... ASNs` appear in logs and `/readyz` returns `200`.
4. Watch `/api/admin/antibot` (or the `antibot_events` table) for 24–48h to inspect `would_block` decisions and confirm zero false positives on legitimate residential ISPs.
5. Flip tiers to `enforce` (and optionally `ANTIBOT_TIER_TICKET=enforce` + `TURNSTILE_BIND_CDATA=true`, which are already wired into the React client) and restart the container.

### 4. Retire Legacy Caddy Blocklist & Cron Scripts

Once the Go faucet is running in `enforce` mode and `/readyz` is healthy:

1. **Disable legacy cron jobs**: remove or comment out the old crontab entries that fetched rezmoss/X4BNet/PX11, scraped `bgp.he.net`, tailed logs, or regenerated Caddy blocklists (`crontab -e` and `/etc/cron.d/*`).
2. **Clean up Caddyfile**: remove the `import /path/to/blocklist.caddy` (or `@blocked remote_ip ...` / `abort`) directives from your Caddy site block, keeping only the reverse proxy to `127.0.0.1:8097` (where Caddy sets `X-Forwarded-For` to the real client IP).
3. **Reload Caddy & verify**:
   ```bash
   caddy validate --config /etc/caddy/Caddyfile
   systemctl reload caddy
   curl -sI https://your-faucet-domain/healthz
   ```
4. **Archive old scripts**: move the retired Python/bash anti-bot scripts and generated Caddy blocklist files to a backup directory before deleting them.

### Tradeoff: `REQUIRE_SIGNED_CLAIM` (Blocknet Stealth Addresses)

Because Blocknet supports generating fresh stealth receiving addresses per claim, an attacker can dodge per-address cooldowns if they also rotate IPs. Enabling `REQUIRE_SIGNED_CLAIM=true` (or toggling `require_signed_claim` in settings) requires wallet sign-in via `AUTH_API_KEY` and binds cooldowns to the authenticated wallet identity. Tradeoff: adds sign-in friction for casual first-time claimants, so it defaults to `false`.
