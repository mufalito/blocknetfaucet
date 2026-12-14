import { type FormEvent, useCallback, useEffect, useRef, useState } from "react";
import { Link } from "react-router-dom";
import { api, ApiError, type ClaimTicket, type FaucetConfig, type RecentClaim } from "../api";
import AdSlot from "../components/AdSlot";
import CopyBtn from "../components/CopyBtn";
import Header from "../components/Header";
import Result, { type DripOutcome } from "../components/Result";

declare global {
  interface Window {
    turnstile?: {
      render: (el: HTMLElement, opts: Record<string, unknown>) => string;
      reset: (widget?: string) => void;
      remove?: (widget?: string) => void;
    };
  }
}

const REF_CODE_RE = /^[0-9a-f]{10}$/;

export default function Faucet() {
  const [config, setConfig] = useState<FaucetConfig | null>(null);
  const [ticketInfo, setTicketInfo] = useState<ClaimTicket | null>(null);
  const [ticketAttempted, setTicketAttempted] = useState(false);
  const [claims, setClaims] = useState<RecentClaim[] | null>(null);
  const [address, setAddress] = useState("");
  const [result, setResult] = useState<DripOutcome | null>(null);
  const [token, setToken] = useState("");
  const [busy, setBusy] = useState(false);
  const turnstileHost = useRef<HTMLDivElement>(null);
  const turnstileWidget = useRef<string | undefined>(undefined);

  const loadRecent = useCallback(() => {
    api.recent().then((r) => setClaims(r.claims)).catch(() => undefined);
  }, []);

  const mintTicket = useCallback(() => {
    api
      .claimTicket()
      .then((t) => {
        setTicketInfo(t);
        setTicketAttempted(true);
      })
      .catch(() => {
        setTicketInfo(null);
        setTicketAttempted(true);
      });
  }, []);

  useEffect(() => {
    api.config().then(setConfig).catch((e) => {
      setResult({ error: e instanceof ApiError ? e.message : "request failed" });
    });

    // Mint a single-use claim ticket + Turnstile cData binding on page load.
    mintTicket();

    // Referral landing: stash a well-formed ?ref= code (cookie set by the
    // API), then clean the URL.
    const params = new URLSearchParams(window.location.search);
    const ref = params.get("ref") ?? "";
    if (REF_CODE_RE.test(ref)) {
      api.ref(ref).catch(() => undefined);
      params.delete("ref");
      const qs = params.toString();
      window.history.replaceState({}, "", `${window.location.pathname}${qs ? `?${qs}` : ""}`);
    }

    loadRecent();
    const timer = setInterval(loadRecent, 15000);
    return () => clearInterval(timer);
  }, [loadRecent, mintTicket]);

  // Turnstile widget — rendered explicitly with action + cData bound to the
  // minted claim ticket, and re-rendered whenever a fresh ticket is minted.
  useEffect(() => {
    if (!config?.turnstileSitekey || !ticketAttempted) return;
    if (!document.getElementById("cf-turnstile-script")) {
      const s = document.createElement("script");
      s.id = "cf-turnstile-script";
      s.src = "https://challenges.cloudflare.com/turnstile/v0/api.js?render=explicit";
      s.async = true;
      document.head.appendChild(s);
    }

    const renderWidget = () => {
      const ts = window.turnstile;
      if (!ts || !turnstileHost.current) return false;
      if (turnstileWidget.current !== undefined) {
        try {
          ts.remove?.(turnstileWidget.current);
        } catch {
          /* ignore */
        }
        turnstileWidget.current = undefined;
      }
      turnstileHost.current.innerHTML = "";
      const opts: Record<string, unknown> = {
        sitekey: config.turnstileSitekey,
        theme: "light",
        callback: (v: string) => setToken(v),
        "expired-callback": () => setToken(""),
      };
      if (ticketInfo?.action) opts.action = ticketInfo.action;
      if (ticketInfo?.cdata) opts.cData = ticketInfo.cdata;
      turnstileWidget.current = ts.render(turnstileHost.current, opts);
      return true;
    };

    if (!renderWidget()) {
      const timer = setInterval(() => {
        if (renderWidget()) clearInterval(timer);
      }, 200);
      return () => clearInterval(timer);
    }
  }, [config, ticketAttempted, ticketInfo]);

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (busy) return;
    setBusy(true);
    try {
      const r = await api.drip(address, token || undefined, ticketInfo?.ticket);
      setResult(r);
      setAddress("");
      loadRecent();
    } catch (err) {
      setResult({ error: err instanceof ApiError ? err.message : "request failed" });
    } finally {
      setToken("");
      setBusy(false);
      // Mint a fresh single-use ticket + Turnstile cData for the next claim.
      mintTicket();
    }
  };

  const sidebar = config?.banners.sidebar ?? [];

  return (
    <>
      <Header wide>
        <nav className="flex items-center gap-1" aria-label="Primary">
          {config?.signinEnabled ? (
            <>
              <Link to="/perks" className="f-nav-link">
                Perks
              </Link>
              <Link to="/signin" className="f-nav-link">
                Sign in
              </Link>
            </>
          ) : null}
        </nav>
      </Header>

      <main className="f-shell-wide py-5">
        {(config?.banners.top.length ?? 0) > 0 ? (
          <section className="mb-4 space-y-2.5" aria-label="Sponsored">
            {config?.banners.top.map((b) => (
              <AdSlot key={b.id} banner={b} className="mx-auto w-fit" />
            ))}
          </section>
        ) : null}

        <div className={`grid items-start gap-5 ${sidebar.length > 0 ? "lg:grid-cols-[minmax(0,1fr)_310px]" : ""}`}>
          <div className="space-y-5">
            {/* Main Claim Panel */}
            <section className="f-card">
              <div className="f-panel-head">
                <h1 className="f-panel-title">Claim Free BNT</h1>
                {config ? (
                  <div className="flex flex-wrap items-center gap-1.5 text-[11px] font-bold text-[#3a4e67]">
                    <span className="f-chip">{config.amountBnt} BNT / claim</span>
                    <span className="f-chip">{config.cooldownHours}h cooldown</span>
                    <span className="f-chip">{config.dailyCapBnt} BNT daily cap</span>
                  </div>
                ) : null}
              </div>

              <div className="p-4">
                <p className="mb-3 text-[13px] text-[#3a4554]">
                  Enter your Blocknet (BNT) receiving address or <code className="rounded bg-[#eef2f7] px-1 py-0.5 text-[12px]">$blocknet.id</code> name below to receive a payout directly to your wallet.
                </p>

                {result ? <Result result={result} /> : null}

                <form onSubmit={submit} className="space-y-3">
                  <div className="grid gap-2.5 sm:grid-cols-[1fr_auto]">
                    <input
                      type="text"
                      name="address"
                      placeholder="BNT address or $blocknet.id name"
                      autoComplete="off"
                      spellCheck={false}
                      required
                      disabled={busy}
                      className="f-input min-w-0 disabled:opacity-60"
                      value={address}
                      onChange={(e) => setAddress(e.target.value)}
                    />
                    <button
                      type="submit"
                      className="f-btn shrink-0 disabled:cursor-not-allowed disabled:opacity-65"
                      disabled={busy}
                    >
                      {busy ? "Sending..." : `Get ${config?.amountBnt ?? ""} BNT`}
                    </button>
                  </div>
                  {config?.turnstileSitekey ? <div ref={turnstileHost} className="min-h-[65px]" /> : null}
                </form>
              </div>
            </section>

            {(config?.banners.grid.length ?? 0) > 0 ? (
              <section className="grid items-start gap-3 sm:grid-cols-2" aria-label="Sponsored">
                {config?.banners.grid.map((b) => (
                  <AdSlot key={b.id} banner={b} />
                ))}
              </section>
            ) : null}

            {/* Recent Payouts Ledger */}
            <section className="f-card overflow-hidden">
              <div className="f-panel-head">
                <h2 className="f-panel-title">Recent Payouts</h2>
                <span className="text-[11px] text-[#52637a]">Auto-refreshes every 15s</span>
              </div>

              {claims === null ? (
                <div className="p-4 text-[12px] text-[#5c6a7d]">Loading recent transactions...</div>
              ) : claims.length === 0 ? (
                <div className="p-4 text-[12px] text-[#5c6a7d]">No payouts yet — be the first to claim.</div>
              ) : (
                <div className="overflow-x-auto">
                  <table className="w-full border-collapse">
                    <thead>
                      <tr>
                        <th className="f-th w-24">Time</th>
                        <th className="f-th">Recipient</th>
                        <th className="f-th hidden sm:table-cell">Transaction</th>
                        <th className="f-th text-right">Amount</th>
                      </tr>
                    </thead>
                    <tbody>
                      {claims.map((c) => (
                        <tr key={c.txid} className="f-row-zebra">
                          <td className="f-td whitespace-nowrap text-[#5a687a]">{c.when}</td>
                          <td className="f-td font-mono">
                            <div className="flex items-center gap-1.5">
                              <span className="truncate" title={c.addressFull}>
                                {c.address}
                              </span>
                              <CopyBtn text={c.addressFull} title="Copy address" />
                            </div>
                          </td>
                          <td className="f-td hidden font-mono sm:table-cell">
                            <div className="flex items-center gap-1.5">
                              <a
                                className="text-[#1d5a96] hover:underline"
                                href={c.txUrl}
                                target="_blank"
                                rel="noopener"
                                title={c.txid}
                              >
                                {c.txid}
                              </a>
                              <CopyBtn text={c.txid} title="Copy txid" />
                            </div>
                          </td>
                          <td className="f-td whitespace-nowrap text-right">
                            <span className="f-badge">+{c.amountBnt} BNT</span>
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              )}
            </section>

            {config?.donationAddress ? (
              <section className="f-card">
                <div className="f-panel-head">
                  <h2 className="f-panel-title">Donate to the Faucet</h2>
                </div>
                <div className="p-4">
                  <p className="mb-2.5 text-[12px] text-[#445163]">
                    Help keep payouts running by sending BNT to the faucet reserve address:
                  </p>
                  <div className="flex items-center gap-2">
                    <code className="block min-w-0 flex-1 break-all rounded-[2px] border border-[#c3cbd6] bg-[#f5f7fa] px-3 py-2 font-mono text-[12px] text-[#1e2d40]">
                      {config.donationAddress}
                    </code>
                    <CopyBtn text={config.donationAddress} title="Copy donation address" />
                  </div>
                </div>
              </section>
            ) : null}
          </div>

          {sidebar.length > 0 ? (
            <aside className="hidden space-y-3 lg:sticky lg:top-16 lg:block" aria-label="Sponsored">
              {sidebar.map((b) => (
                <AdSlot key={b.id} banner={b} className="mx-auto" />
              ))}
            </aside>
          ) : null}
        </div>

        {(config?.banners.bottom.length ?? 0) > 0 ? (
          <section className="mt-5 space-y-2.5" aria-label="Sponsored">
            {config?.banners.bottom.map((b) => (
              <AdSlot key={b.id} banner={b} className="mx-auto w-fit" />
            ))}
          </section>
        ) : null}
      </main>

      <footer className="mt-6 border-t border-[#c4ccd7] bg-[#dde2ea]">
        <div className="f-shell-wide flex flex-wrap items-center justify-between gap-2 py-3 text-[11px] text-[#4c5b70]">
          <span>Blocknet (BNT) Faucet</span>
          <span>Payouts powered by OalgoPay</span>
        </div>
      </footer>
    </>
  );
}
