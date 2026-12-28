import { useLayoutEffect, useRef, useState } from "react";
import { Link } from "react-router-dom";
import { AlertTriangle, ArrowRight, CircleCheck, Clock, Inbox, Pause, RefreshCw, XCircle } from "lucide-react";
import { cn } from "@/lib/utils";
import { Drawer } from "@/pages/connections/detail/Drawer";

export interface Attention {
  key: string;
  tone: "failed" | "lagging" | "degraded" | "paused";
  icon?: "failed" | "lagging" | "warning" | "paused" | "inbox" | "retry";
  text: string;
  to?: string;
  onClick?: () => void;
}

const ICONS = { failed: XCircle, lagging: Clock, warning: AlertTriangle, paused: Pause, inbox: Inbox, retry: RefreshCw };

/** Every problem as a chip on one fixed-height row; chips that do not fit are listed behind "+N more". */
export function AttentionStrip({ items, emptyText, alerts }: { items: Attention[]; emptyText: string; alerts?: number }) {
  const row = useRef<HTMLDivElement>(null);
  const [hidden, setHidden] = useState(0);
  const [open, setOpen] = useState(false);

  // Chips wrap; anything on a second line is hidden (and out of the tab order) rather than cut off.
  useLayoutEffect(() => {
    const el = row.current;
    if (!el) return;
    const measure = () => {
      const chips = Array.from(el.children) as HTMLElement[];
      const firstLine = chips[0]?.offsetTop ?? 0;
      let n = 0;
      for (const chip of chips) {
        const wrapped = chip.offsetTop > firstLine;
        chip.style.visibility = wrapped ? "hidden" : "";
        if (wrapped) n += 1;
      }
      setHidden(n);
    };
    measure();
    const observer = new ResizeObserver(measure);
    observer.observe(el);
    return () => observer.disconnect();
  }, [items]);

  const chip = (a: Attention, inList = false) => {
    const Icon = ICONS[a.icon ?? "warning"];
    const cls = cn(
      "inline-flex items-center gap-1.5 rounded-md border px-2.5 focus-visible:-outline-offset-2",
      inList ? "min-h-9 w-full py-1.5 text-left" : "h-7 max-w-[min(18rem,100%)] shrink-0 whitespace-nowrap",
      (a.to || a.onClick) && "hover:brightness-110",
    );
    const style = {
      color: `var(--status-${a.tone})`,
      borderColor: `var(--status-${a.tone}-line)`,
      background: `var(--status-${a.tone}-soft)`,
    };
    const body = (
      <>
        <Icon className="size-3.5 shrink-0" aria-hidden="true" />
        <span className={inList ? "min-w-0 [overflow-wrap:anywhere]" : "truncate"}>{a.text}</span>
      </>
    );
    return a.to ? (
      <Link key={a.key} to={a.to} className={cls} style={style} title={a.text}>
        {body}
      </Link>
    ) : (
      <button
        key={a.key}
        type="button"
        onClick={() => {
          setOpen(false);
          a.onClick?.();
        }}
        className={cls}
        style={style}
        title={a.text}
      >
        {body}
      </button>
    );
  };

  return (
    <div className="flex h-10 shrink-0 items-center gap-2 rounded-lg border border-border bg-card pl-3 pr-1.5 text-ui">
      <b className="whitespace-nowrap font-semibold max-sm:sr-only">
        Needs attention {items.length > 0 && <span className="num font-normal text-muted-foreground">{items.length}</span>}
      </b>
      {items.length === 0 ? (
        <span className="flex min-w-0 flex-1 items-center gap-1.5 text-muted-foreground">
          <CircleCheck className="size-3.5 shrink-0" aria-hidden="true" />
          <span className="truncate">{emptyText}</span>
        </span>
      ) : (
        <div ref={row} className="relative flex h-7 min-w-0 flex-1 flex-wrap content-start items-center gap-1.5 overflow-hidden">
          {items.map((a) => chip(a))}
        </div>
      )}
      {hidden > 0 && items.length > 0 && (
        <button
          type="button"
          onClick={() => setOpen(true)}
          className="h-7 shrink-0 whitespace-nowrap rounded-md border border-border px-2 text-muted-foreground hover:bg-surface-3 hover:text-foreground"
        >
          +{hidden} more
        </button>
      )}
      <Link
        to="/alerts"
        className="flex h-7 shrink-0 items-center gap-1 rounded-md px-2 text-muted-foreground hover:bg-surface-3 hover:text-foreground"
      >
        Alerts{alerts != null ? ` (${alerts})` : ""}
        <ArrowRight className="size-3.5" aria-hidden="true" />
      </Link>
      <Drawer open={open} onClose={() => setOpen(false)} title={`Needs attention (${items.length})`}>
        <div className="flex flex-col gap-2">{items.map((a) => chip(a, true))}</div>
      </Drawer>
    </div>
  );
}
