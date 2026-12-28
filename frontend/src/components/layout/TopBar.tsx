import { Fragment, useMemo } from "react";
import { useLocation, Link } from "react-router-dom";
import { Menu, Search, ChevronRight } from "lucide-react";
import { useUIStore } from "@/stores/ui-store";
import { useCommandPalette } from "@/components/command-palette/palette";
import { ALL_NAV_ITEMS } from "@/lib/nav";
import { cn } from "@/lib/utils";
import { ThemeToggle } from "./ThemeToggle";
import { useDisplayUser } from "@/hooks/use-display-user";
import { AccountMenu } from "./Sidebar";

const LABEL_BY_PATH = new Map(ALL_NAV_ITEMS.map((i) => [i.to.replace(/^\//, ""), i.label]));
const WORDS: Record<string, string> = { new: "New", edit: "Edit", dlq: "Dead letter queue" };

function prettySegment(seg: string, path: string): string {
  if (LABEL_BY_PATH.has(path)) return LABEL_BY_PATH.get(path)!;
  if (WORDS[seg]) return WORDS[seg];
  if (/^[0-9a-f]{8,}(-[0-9a-f-]+)?$/i.test(seg) || /^\d+$/.test(seg)) return "Details";
  const name = decodeURIComponent(seg);
  if (name.includes(".")) return name; // a table, whose spelling matters
  const s = name.replace(/-/g, " ");
  return s.charAt(0).toUpperCase() + s.slice(1);
}

function Breadcrumbs() {
  const { pathname } = useLocation();
  const crumbs = useMemo(() => {
    const segments = pathname.split("/").filter(Boolean);
    return segments.map((seg, i) => {
      const path = segments.slice(0, i + 1).join("/");
      return { to: `/${path}`, label: prettySegment(seg, path) };
    });
  }, [pathname]);
  if (crumbs.length === 0) return null;
  const last = crumbs[crumbs.length - 1];

  return (
    <nav aria-label="Breadcrumb" className="min-w-0">
      <span className="block truncate text-sm font-medium text-foreground md:hidden" aria-current="page">
        {last.label}
      </span>
      <ol className="hidden min-w-0 items-center gap-1 text-ui md:flex">
        {crumbs.map((c, i) => {
          const isLast = i === crumbs.length - 1;
          return (
            <Fragment key={c.to}>
              {i > 0 && <ChevronRight className="size-3.5 shrink-0 text-faint" aria-hidden="true" />}
              <li className={cn("min-w-0", isLast ? "shrink" : "shrink-[2]")}>
                {isLast ? (
                  <span aria-current="page" className="block truncate font-medium text-foreground">
                    {c.label}
                  </span>
                ) : (
                  <Link
                    to={c.to}
                    className="block truncate rounded-[4px] text-muted-foreground transition-colors hover:text-foreground"
                  >
                    {c.label}
                  </Link>
                )}
              </li>
            </Fragment>
          );
        })}
      </ol>
    </nav>
  );
}

const isMac = typeof navigator !== "undefined" && /Mac|iPhone|iPad/.test(navigator.platform || navigator.userAgent);

export function TopBar() {
  const setMobileNavOpen = useUIStore((s) => s.setMobileNavOpen);
  const openPalette = useCommandPalette((s) => s.setOpen);
  const { initials, name } = useDisplayUser();

  return (
    <header className="sticky top-0 z-[var(--z-sticky)] h-[var(--topbar-h)] shrink-0 border-b border-border bg-background">
      <div className="mx-auto flex h-full w-full max-w-[var(--content-max)] items-center gap-2 px-3 md:px-6 lg:px-8">
      <button
        type="button"
        onClick={() => setMobileNavOpen(true)}
        aria-label="Open navigation"
        className="relative hit-area -ml-1 flex size-9 shrink-0 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-surface-3 hover:text-foreground md:hidden"
      >
        <Menu className="size-5" />
      </button>

      <div className="min-w-0 flex-1">
        <Breadcrumbs />
      </div>

      <div className="flex shrink-0 items-center gap-1">
        <button
          type="button"
          onClick={() => openPalette(true)}
          aria-label="Search and commands"
          aria-keyshortcuts={isMac ? "Meta+K" : "Control+K"}
          className={cn(
            "relative hit-area flex h-9 items-center gap-2 rounded-md text-muted-foreground transition-colors hover:text-foreground",
            "w-9 justify-center hover:bg-surface-3",
            "sm:w-56 sm:justify-start sm:border sm:border-border sm:bg-surface-1 sm:px-2.5 sm:hover:border-border-strong sm:hover:bg-surface-1 lg:w-64",
          )}
        >
          <Search className="size-4 shrink-0" />
          <span className="hidden flex-1 text-left text-ui sm:inline">Search or jump to…</span>
          <kbd className="hidden h-5 items-center rounded-[4px] border border-border bg-surface-2 px-1.5 font-sans text-[11px] font-medium text-muted-foreground sm:inline-flex">
            {isMac ? "⌘K" : "Ctrl K"}
          </kbd>
        </button>

        <ThemeToggle />

        <AccountMenu side="bottom" align="end">
          <button
            type="button"
            aria-label={`Account: ${name}`}
            className="relative hit-area flex size-9 items-center justify-center rounded-md transition-colors hover:bg-surface-3 md:hidden"
          >
            <span className="flex size-7 items-center justify-center rounded-full bg-primary/16 text-[11px] font-semibold text-accent-text">
              {initials}
            </span>
          </button>
        </AccountMenu>
      </div>
      </div>
    </header>
  );
}
