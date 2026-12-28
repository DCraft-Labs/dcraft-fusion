import type { ReactNode } from "react";
import { Link } from "react-router-dom";
import { MoreHorizontal } from "lucide-react";
import { Button } from "@/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { useBreakpoint } from "@/components/ui/use-media-query";

export interface HeaderAction {
  label: string;
  icon: ReactNode;
  onSelect?: () => void;
  href?: string;
  loading?: boolean;
  destructive?: boolean;
  /** Filled button (Activate, Resume). */
  primary?: boolean;
}

/**
 * One row: name, badges, actions. Buttons shrink to icons when the row is
 * narrow; on phones all but the state action move into the menu.
 */
export function DetailHeader({
  title,
  meta,
  actions,
  stateAction,
  menu,
}: {
  title: string;
  meta: ReactNode;
  actions: HeaderAction[];
  stateAction: HeaderAction;
  menu: HeaderAction[];
}) {
  const desktop = useBreakpoint("md");
  const inline = desktop ? [...actions, stateAction] : [stateAction];
  const menuItems = desktop ? menu : [...actions, ...menu];
  return (
    <header className="@container flex min-h-9 shrink-0 items-center gap-3">
      <div className="flex min-w-0 flex-1 items-center gap-3">
        <h1 className="min-w-0 truncate text-lg font-semibold tracking-[-0.015em] md:text-xl" title={title}>
          {title}
        </h1>
        {meta}
      </div>
      <div className="flex shrink-0 items-center gap-2">
        {inline.map((a) => {
          const body = (
            <>
              {!a.loading && a.icon}
              <span className="@max-[920px]:sr-only">{a.label}</span>
            </>
          );
          const cls = "h-8 @max-[920px]:w-8 @max-[920px]:px-0";
          const variant = a.primary ? "default" : "outline";
          return a.href ? (
            <Button key={a.label} asChild variant={variant} size="sm" className={cls}>
              <Link to={a.href} title={a.label}>
                {body}
              </Link>
            </Button>
          ) : (
            <Button key={a.label} variant={variant} size="sm" className={cls} title={a.label} loading={a.loading} onClick={a.onSelect}>
              {body}
            </Button>
          );
        })}
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <Button variant="outline" size="sm" className="size-8 px-0" aria-label="More actions">
              <MoreHorizontal />
            </Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end" className="min-w-52">
            {menuItems.map((a) => (
              <div key={a.label}>
                {a.destructive && <DropdownMenuSeparator />}
                {a.href ? (
                  <DropdownMenuItem asChild>
                    <Link to={a.href}>
                      {a.icon}
                      {a.label}
                    </Link>
                  </DropdownMenuItem>
                ) : (
                  <DropdownMenuItem destructive={a.destructive} disabled={a.loading} onSelect={() => a.onSelect?.()}>
                    {a.icon}
                    {a.label}
                  </DropdownMenuItem>
                )}
              </div>
            ))}
          </DropdownMenuContent>
        </DropdownMenu>
      </div>
    </header>
  );
}
