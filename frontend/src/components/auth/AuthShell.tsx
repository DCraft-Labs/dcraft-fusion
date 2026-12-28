import { useEffect, useRef, type CSSProperties, type ReactNode } from "react";
import { ChangeStream } from "./ChangeStream";
import { FusionWordmark } from "./FusionMark";
import "./auth.css";

const delay = (ms: number) => ({ "--auth-delay": `${ms}ms` }) as CSSProperties;

export function AuthShell({ children }: { children: ReactNode }) {
  const shellRef = useRef<HTMLDivElement>(null);
  const brandRef = useRef<HTMLDivElement>(null);
  const copyRef = useRef<HTMLDivElement>(null);
  const year = new Date().getFullYear();

  // Entrance keyframes start transparent; a tab that isn't producing frames
  // (background load, headless capture) would leave them stuck there.
  useEffect(() => {
    const shell = shellRef.current;
    if (!shell || typeof shell.getAnimations !== "function") return;
    const timer = window.setTimeout(() => {
      for (const animation of shell.getAnimations({ subtree: true })) {
        const iterations = animation.effect?.getComputedTiming().iterations;
        if (iterations !== Infinity && animation.playState !== "finished") animation.finish();
      }
    }, 1400);
    return () => window.clearTimeout(timer);
  }, []);

  return (
    <div ref={shellRef} className="auth-shell">
      <section className="auth-hero" aria-labelledby="auth-headline">
        <ChangeStream avoidTop={brandRef} avoidBottom={copyRef} />
        <div ref={copyRef} className="auth-hero-copy">
          <h1 id="auth-headline" className="auth-headline">
            <span className="auth-reveal-line" style={delay(80)}>
              Every change,
            </span>{" "}
            <span className="auth-reveal-line" style={delay(170)}>
              landed<span className="auth-period">.</span>
            </span>
          </h1>
          <p className="auth-sub auth-enter" style={delay(320)}>
            Fusion CDC streams every insert, update and delete from MongoDB, PostgreSQL and MySQL into
            your Iceberg lakehouse, in commit order.
          </p>
          <ul className="auth-legend auth-enter" style={delay(420)} aria-label="Change types shown in the diagram">
            <li>
              <svg viewBox="0 0 12 12" aria-hidden="true">
                <circle cx="6" cy="6" r="3.6" fill="var(--auth-insert)" />
              </svg>
              insert
            </li>
            <li>
              <svg viewBox="0 0 12 12" aria-hidden="true">
                <path d="M6 1.6 10.4 6 6 10.4 1.6 6Z" fill="var(--auth-update)" />
              </svg>
              update
            </li>
            <li>
              <svg viewBox="0 0 12 12" aria-hidden="true">
                <circle cx="6" cy="6" r="3.4" fill="none" stroke="var(--auth-delete)" strokeWidth="1.6" />
              </svg>
              delete
            </li>
          </ul>
        </div>
      </section>

      <div className="auth-side">
        <div ref={brandRef} className="auth-brand">
          <span className="auth-enter" style={delay(120)}>
            <FusionWordmark />
          </span>
        </div>
        <main className="auth-panel">
          <div className="auth-enter auth-enter-panel" style={delay(200)}>
            {children}
          </div>
        </main>
        <footer className="auth-foot">
          <span>© {year} DCraft</span>
          <span>Fusion CDC console</span>
        </footer>
      </div>
    </div>
  );
}

export function AuthHeading({ title, children }: { title: string; children?: ReactNode }) {
  return (
    <div className="auth-heading">
      <h2>{title}</h2>
      {children && <p>{children}</p>}
    </div>
  );
}

export function AuthAlert({ id, children }: { id?: string; children: ReactNode }) {
  return (
    <div id={id} role="alert" className="auth-alert">
      <svg viewBox="0 0 16 16" aria-hidden="true" className="auth-alert-icon">
        <circle cx="8" cy="8" r="6.25" fill="none" stroke="currentColor" strokeWidth="1.5" />
        <path d="M8 4.75v3.75" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" />
        <circle cx="8" cy="11.1" r="0.9" fill="currentColor" />
      </svg>
      <span>{children}</span>
    </div>
  );
}

export function AuthSpinner() {
  return (
    <svg className="auth-spinner" viewBox="0 0 20 20" aria-hidden="true">
      <circle cx="10" cy="10" r="7.5" fill="none" stroke="currentColor" strokeOpacity="0.3" strokeWidth="2" />
      <path d="M17.5 10a7.5 7.5 0 0 0-7.5-7.5" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" />
    </svg>
  );
}

export function ArrowGlyph() {
  return (
    <svg className="auth-arrow" viewBox="0 0 16 16" aria-hidden="true">
      <path d="M3 8h9.5M8.5 4l4 4-4 4" fill="none" stroke="currentColor" strokeWidth="1.6" strokeLinecap="round" strokeLinejoin="round" />
    </svg>
  );
}
