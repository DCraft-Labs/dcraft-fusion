import type { ReactNode } from "react";
import { Link } from "react-router-dom";
import { ChevronLeft, MoreHorizontal } from "lucide-react";
import { cn } from "@/lib/utils";
import { Button } from "./button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "./dropdown-menu";
import { useBreakpoint } from "./use-media-query";

/** A secondary page action: inline button on >=768px, an item in the "More" menu below. */
export interface PageAction {
  label: string;
  onSelect?: () => void;
  /** Navigate instead of calling onSelect. */
  href?: string;
  icon?: ReactNode;
  destructive?: boolean;
  disabled?: boolean;
  loading?: boolean;
}

interface PageHeaderProps {
  title: ReactNode;
  description?: ReactNode;
  /** Quiet context line above the title (e.g. parent resource). Sentence case, not an eyebrow. */
  kicker?: ReactNode;
  /** Back link above the title; most useful on detail pages (breadcrumbs truncate on mobile). */
  back?: { to: string; label: string };
  /** Row under the title for status + key facts (StatusBadge, FlowPath, RelativeTime...). */
  meta?: ReactNode;
  /** Primary action(s); always visible. */
  actions?: ReactNode;
  /**
   * Secondary actions. Non-destructive ones render inline on >=768px; everything
   * collapses into a "More actions" menu below. Destructive ones always live in the menu.
   */
  secondaryActions?: PageAction[];
  /** Leading visual (e.g. <ConnectorIcon framed size={32} />). */
  icon?: ReactNode;
  className?: string;
}

export function PageHeader({
  title,
  description,
  kicker,
  back,
  meta,
  actions,
  secondaryActions,
  icon,
  className,
}: PageHeaderProps) {
  const desktop = useBreakpoint("md");
  const secondary = secondaryActions?.filter(Boolean) ?? [];
  const hasActions = Boolean(actions) || secondary.length > 0;
  const plain = secondary.filter((a) => !a.destructive);
  const destructive = secondary.filter((a) => a.destructive);
  const menuPlain = desktop ? [] : plain;
  const showMenu = desktop ? destructive.length > 0 : secondary.length > 0;

  return (
    <header
      /* Actions drop under the title rather than squeezing it into a narrow column. */
      className={cn("flex min-w-0 flex-col gap-4 lg:flex-row lg:flex-wrap lg:items-start lg:justify-between lg:gap-x-8", className)}
    >
      <div className="min-w-0 flex-1 lg:basis-[26rem]">
        {back && (
          <Link
            to={back.to}
            className="group -ml-1 mb-2 inline-flex max-w-full items-center gap-0.5 rounded-md px-1 py-0.5 text-ui text-muted-foreground transition-colors hover:text-foreground"
          >
            <ChevronLeft className="size-4 shrink-0 transition-transform duration-150 group-hover:-translate-x-0.5" />
            <span className="truncate">{back.label}</span>
          </Link>
        )}
        {kicker && <div className="mb-1 truncate text-ui text-muted-foreground">{kicker}</div>}
        <div className="flex min-w-0 items-start gap-3">
          {icon && <div className="flex shrink-0 items-center pt-0.5">{icon}</div>}
          <div className="min-w-0">
            <h1 className="break-words text-xl font-semibold tracking-[-0.015em] text-foreground">{title}</h1>
            {description && <p className="mt-1 max-w-[72ch] text-sm text-muted-foreground">{description}</p>}
          </div>
        </div>
        {meta && (
          <div className="mt-3 flex min-w-0 flex-wrap items-center gap-x-4 gap-y-2 text-ui text-muted-foreground">
            {meta}
          </div>
        )}
      </div>

      {hasActions && (
        <div className="flex shrink-0 flex-wrap items-center gap-2">
          {desktop && plain.map((a) => <SecondaryButton key={a.label} action={a} />)}
          {actions}
          {showMenu && (
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <Button variant="outline" size="icon" aria-label="More actions">
                  <MoreHorizontal />
                </Button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="end" className="min-w-52">
                {menuPlain.map((a) => (
                  <MenuAction key={a.label} action={a} />
                ))}
                {menuPlain.length > 0 && destructive.length > 0 && <DropdownMenuSeparator />}
                {destructive.map((a) => (
                  <MenuAction key={a.label} action={a} />
                ))}
              </DropdownMenuContent>
            </DropdownMenu>
          )}
        </div>
      )}
    </header>
  );
}

function SecondaryButton({ action }: { action: PageAction }) {
  const cls = action.destructive ? "text-[var(--status-failed)] hover:text-[var(--status-failed)]" : undefined;
  if (action.href && !action.disabled) {
    return (
      <Button variant="outline" asChild className={cls}>
        <Link to={action.href}>
          {action.icon}
          {action.label}
        </Link>
      </Button>
    );
  }
  return (
    <Button
      variant="outline"
      className={cls}
      onClick={action.onSelect}
      disabled={action.disabled}
      loading={action.loading}
    >
      {!action.loading && action.icon}
      {action.label}
    </Button>
  );
}

function MenuAction({ action }: { action: PageAction }) {
  if (action.href) {
    return (
      <DropdownMenuItem asChild disabled={action.disabled} destructive={action.destructive}>
        <Link to={action.href}>
          {action.icon}
          {action.label}
        </Link>
      </DropdownMenuItem>
    );
  }
  return (
    <DropdownMenuItem
      disabled={action.disabled || action.loading}
      destructive={action.destructive}
      onSelect={() => action.onSelect?.()}
    >
      {action.icon}
      {action.label}
    </DropdownMenuItem>
  );
}
