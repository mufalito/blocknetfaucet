import type { ReactNode } from "react";
import { Link } from "react-router-dom";

export default function Header({ wide = false, children }: { wide?: boolean; children?: ReactNode }) {
  return (
    <header className="f-topbar sticky top-0 z-20">
      <div className={`${wide ? "f-shell-wide" : "f-shell"} flex flex-wrap items-center justify-between gap-3 py-2.5`}>
        <Link to="/" className="flex items-center gap-2.5 no-underline">
          <span className="f-dot" aria-hidden="true">B</span>
          <span className="text-[15px] font-bold tracking-tight text-white [text-shadow:0_-1px_0_rgba(0,0,0,0.45)]">
            Blocknet Faucet
          </span>
        </Link>
        {children}
      </div>
    </header>
  );
}
