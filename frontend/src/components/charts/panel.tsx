import type { ReactNode } from "react";
import { Link } from "react-router-dom";
import { ArrowRight } from "lucide-react";
import { cn } from "@/lib/utils";

/*
 * Building blocks for one-viewport screens: a panel whose header and footer stay
 * put while its body scrolls, and the phone/tablet switcher that shows one panel
 * at a time. Panels are size containers, so columns drop by panel width.
 */

interface PanelProps {
  title: ReactNode;
  /** Quiet count next to the title. */
  count?: ReactNode;
  /** Right-aligned header controls. */
  actions?: ReactNode;
  footer?: ReactNode;
  children?: ReactNode;
  className?: string;
  bodyClassName?: string;
}

export function Panel({ title, count, actions, footer, children, className, bodyClassName }: PanelProps) {
  const name = typeof title === "string" ? title : undefined;
  return (
    <section
      aria-label={name}
      className={cn("@container flex min-h-0 min-w-0 flex-col overflow-hidden rounded-lg border border-border bg-card", className)}
    >
      <header className="flex min-h-11 shrink-0 items-center gap-2.5 px-4 py-1.5 [@media(max-height:700px)]:min-h-9 [@media(max-height:700px)]:py-0.5">
        <h2 className="whitespace-nowrap text-sm font-semibold text-foreground">{title}</h2>
        {count != null && <span className="min-w-0 truncate text-xs text-muted-foreground">{count}</span>}
        {actions && <div className="ml-auto flex min-w-0 shrink-0 items-center gap-2">{actions}</div>}
      </header>
      {/* relative: absolutely positioned children (sr-only text) must not stretch the page */}
      <div
        className={cn("relative min-h-0 flex-1 overflow-auto overscroll-contain", bodyClassName)}
        tabIndex={0}
        role="group"
        aria-label={name ? `${name} content` : undefined}
      >
        {children}
      </div>
      {footer && (
        <footer className="flex min-h-8 shrink-0 items-center gap-2 border-t border-border-subtle px-4 py-1 text-xs text-muted-foreground">
          {footer}
        </footer>
      )}
    </section>
  );
}

const FOOTER_ACTION =
  "ml-auto inline-flex shrink-0 items-center gap-1 rounded-[4px] py-0.5 font-medium text-accent-text hover:underline hover:underline-offset-4";

/** "View all" / "open" at the right end of a panel footer. */
export function FooterAction({ to, onClick, children }: { to?: string; onClick?: () => void; children: ReactNode }) {
  const body = (
    <>
      {children}
      <ArrowRight className="size-3.5" aria-hidden="true" />
    </>
  );
  return to ? (
    <Link to={to} className={FOOTER_ACTION}>
      {body}
    </Link>
  ) : (
    <button type="button" onClick={onClick} className={FOOTER_ACTION}>
      {body}
    </button>
  );
}

/** A line of explanation inside a panel body ("not reported", "no commits yet"). */
export function PanelNote({ children, className }: { children: ReactNode; className?: string }) {
  return <p className={cn("px-4 py-3 text-ui text-muted-foreground", className)}>{children}</p>;
}

/** Below `lg` only one panel fits: pick it here. */
export function Segments<K extends string>({
  options,
  value,
  onChange,
  label,
}: {
  options: ReadonlyArray<readonly [K, string]>;
  value: K;
  onChange: (value: K) => void;
  label: string;
}) {
  return (
    <div role="group" aria-label={label} className="flex shrink-0 overflow-hidden rounded-lg border border-border lg:hidden">
      {options.map(([key, text]) => (
        <button
          key={key}
          type="button"
          aria-pressed={value === key}
          onClick={() => onChange(key)}
          className={cn(
            "h-9 flex-1 text-ui font-medium transition-colors focus-visible:-outline-offset-2",
            value === key ? "bg-surface-3 text-foreground" : "text-muted-foreground",
          )}
        >
          {text}
        </button>
      ))}
    </div>
  );
}

/* Fixed-layout tables: widths go on the header cells so hidden columns leave no gap. */
export const TABLE = "w-full table-fixed border-separate border-spacing-0 text-ui";
export const TH =
  "sticky top-0 z-[1] truncate border-y border-border-subtle bg-surface-1 px-2 py-1.5 text-left text-xs font-medium text-muted-foreground first:pl-4 last:pr-4";
export const TD = "overflow-hidden text-ellipsis border-b border-border-subtle px-2 py-1.5 align-middle first:pl-4 last:pr-4";
