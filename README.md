# Blocknet Faucet

A Blocknet (BNT) faucet written in Go. Visitors claim small amounts of BNT,
can sign in with their wallet to track history and referrals, and the operator
manages settings, bans, banners, and referral rewards from an admin panel.
Payouts and wallet sign-in go through an [oalgopay](https://pay.oalgo.space)
gateway; the faucet itself holds no keys.

The server is a single static binary (pure Go + SQLite) serving a React client.
Anti-bot protection is built in — no external scripts or cron jobs.

## Features

- **Claims** — Turnstile-protected drip with per-address and per-IP cooldowns,
  atomic daily/hourly budget caps, and idempotent gateway payouts.
- **Anti-bot** — datacenter/VPN CIDR blocklists and IP/ASN reputation checks run
  in-process (details below), with per-tier `off`/`shadow`/`enforce` modes.
- **Circuit breaker** — payout velocity anomalies pause claims automatically
  and can notify the operator via webhook.
- **Wallet sign-in & referrals** — signed-in users get claim history, stats, and
  a referral code; referral rewards are paid by the admin, once per referee.
- **Admin panel** — live settings, banners, bans (IP, address, ASN), referral
  approvals and payouts, and anti-bot status.

## Quick start

```bash
cp .env.example .env   # set at least GATEWAY_URL, PAYOUT_API_KEY, ADMIN_PASSWORD
docker compose up -d --build
```

Then open `http://127.0.0.1:8097`.

Local development:

```bash
make test          # go vet + race-enabled tests (fully mocked, no network)
make build-client  # build the React/Vite client into dist/client
make build         # build the Go binary to bin/faucet
./bin/faucet
```

## Configuration

Copy `.env.example` to `.env` — it documents every variable. The important ones:

| Variable | Required | Description |
|---|---|---|
| `GATEWAY_URL` | yes | Base URL of the oalgopay gateway (e.g. `https://pay.oalgo.space`) |
| `PAYOUT_API_KEY` | yes | Gateway payouts API key |
| `ADMIN_PASSWORD` | yes | Admin panel password |
| `AUTH_API_KEY` | no | Gateway auth API key; blank hides wallet sign-in |
| `TURNSTILE_SITEKEY` / `TURNSTILE_SECRET` | no | Cloudflare Turnstile; blank secret disables the check |
| `IP_HEADER` | no | Set to `X-Forwarded-For` only behind a reverse proxy that overwrites it |
| `TRUSTED_PROXY_CIDRS` | no | Peers allowed to supply `IP_HEADER` (default: loopback + private/Docker bridge ranges) |
| `DB_PATH` | no | SQLite file (default `/data/faucet.db` in Docker) |
| `PX11_TOKEN` | no | IP2Proxy PX11 LITE token; blank disables that intel tier |
| `ALERT_WEBHOOK_URL` | no | POSTed when the circuit breaker trips |
| `ANTIBOT_TIER_*` | no | Per-tier mode: `off`, `shadow` (log only), or `enforce` |

Claim amounts, cooldowns, caps, and blocked countries are runtime settings in
the database, editable from the admin panel.

## How anti-bot works

Every claim passes through these checks, cheapest first:

1. **Exemptions and bans** — operator-exempt networks pass; banned IPs,
   addresses, and ASNs are rejected.
2. **Network lists** — the app downloads datacenter/VPN/proxy CIDR ranges
   (rezmoss cloud providers and X4BNet VPN/datacenter lists) and matches the
   client IP against them.
3. **IP reputation** — for new IPs, the app resolves the ASN and checks it
   against the X4BNet ASN lists, ip-api hosting/proxy flags, ASN age
   (Team Cymru), and optionally IP2Proxy PX11 ranges. Established consumer
   ISPs and tier-1 networks are never ASN-banned; a single bad node on a good
   network bans only that IP.
4. **Velocity** — repeated API hits from one IP, or too many distinct
   addresses from one subnet/ASN, trigger step-up friction or a temporary ban.
5. **Claim ticket + Turnstile** — the page mints a single-use ticket bound to
   the client IP; the Turnstile token can optionally be bound to the same
   session. Turnstile verification is fail-closed while configured.
6. **Cooldowns and caps** — per-address and per-IP cooldowns, plus atomic
   daily/hourly budget reservations, so concurrent claims can't overshoot the
   budget. First-seen identities can be queued briefly for re-checking
   (probation, off/`shadow` by default).

List refreshes run inside the app daily (PX11 every ~25 days). A refreshed
list only replaces the previous one if at least 60% of sources loaded and at
least 5,000 ranges were parsed; otherwise the last-good list keeps serving and
its staleness is shown in `/healthz` and the admin panel. While enforced lists
are warming up or stale beyond 48h, claims return `503` — the site stays up,
payouts pause. Each intel tier can be set to `shadow` to log would-block
decisions without rejecting anyone, which is how new tiers should be rolled out.

Client IP is taken from `X-Forwarded-For` only when the connection comes from
a trusted proxy — by default loopback and the private ranges a Docker bridge
gateway appears as when a host-side proxy (e.g. Caddy + Cloudflare Tunnel)
connects through a published port; otherwise the socket peer address is used,
so forwarded headers can't be spoofed.

## API

JSON throughout; errors are `{"error": string}`; cookies are `HttpOnly; SameSite=Lax`.

- `GET /api/config` — public settings and banners
- `GET /api/recent` — recent successful claims
- `POST /api/claim-ticket` — mint a single-use claim ticket
- `POST /api/drip` — claim `{address, turnstileToken?, claimTicket?}`
  (`address` may also be a `$blocknet.id` name)
- `POST /api/auth/challenge`, `POST /api/auth/verify` — wallet sign-in
- `GET /api/me`, `GET /api/me/dashboard` — signed-in user state
- `GET /api/ref/:code` — referral landing (sets a 30-day cookie)
- Admin (`/api/admin/...`, cookie auth): `login`/`logout`, `overview`,
  `settings`, `bans`, `banners`, `referrals` (+ approve/pay), `antibot`
  (status, manual refresh, circuit-breaker reset)
- `GET /healthz` — liveness + anti-bot status
- `GET /readyz` — payout readiness (503 while enforced intel lists are loading/stale)

## Deployment

Docker Compose binds the app to `127.0.0.1:8097` and stores the SQLite database
on the `faucet-data` volume — put it behind a reverse proxy (e.g. Caddy +
Cloudflare Tunnel) and set `IP_HEADER=X-Forwarded-For` for that setup.

Upgrading an existing deployment: stop the container, make sure the volume is
owned by uid `10001` (`docker run --rm -v <volume>:/data alpine chown -R
10001:10001 /data`), start the new version with the anti-bot tiers in `shadow`,
watch `/api/admin/antibot` for a day or two, then switch tiers to `enforce`.
Existing users will need to sign in once after the upgrade; database contents
(claims, settings, bans, banners, referrals) are preserved.

## License

[MIT](LICENSE)
