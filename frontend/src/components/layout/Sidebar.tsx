import { useEffect } from "react";
import { Link, NavLink, useLocation, useNavigate } from "react-router-dom";
import { PanelLeftClose, PanelLeftOpen, User, Settings, KeyRound, LogOut, Moon, Sun, Monitor, ChevronsUpDown } from "lucide-react";
import { useUIStore } from "@/stores/ui-store";
import { useAuthStore } from "@/stores/auth-store";
import { useThemeStore, type ThemePreference } from "@/stores/theme-store";
import { cn } from "@/lib/utils";
import { NAV_GROUPS } from "@/lib/nav";
import { Tooltip } from "@/components/ui/tooltip";
import { useBreakpoint } from "@/components/ui/use-media-query";
import { Sheet, SheetContent, SheetTitle, SheetDescription } from "@/components/ui/sheet";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuRadioGroup,
  DropdownMenuRadioItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { useDisplayUser } from "@/hooks/use-display-user";
import { BrandMark } from "./BrandMark";

/** Account menu (profile, settings, theme, log out). Trigger is supplied by the caller. */
export function AccountMenu({
  children,
  side = "top",
  align = "start",
}: {
  children: React.ReactNode;
  side?: "top" | "bottom" | "right";
  align?: "start" | "end";
}) {
  const navigate = useNavigate();
  const logout = useAuthStore((s) => s.logout);
  const { name, email } = useDisplayUser();
  const preference = useThemeStore((s) => s.preference);
  const setPreference = useThemeStore((s) => s.setPreference);

  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>{children}</DropdownMenuTrigger>
      <DropdownMenuContent side={side} align={align} className="w-60">
        <DropdownMenuLabel className="pb-2">
          <span className="block truncate text-ui font-semibold text-foreground">{name}</span>
          {email && <span className="block truncate font-normal">{email}</span>}
        </DropdownMenuLabel>
        <DropdownMenuSeparator />
        <DropdownMenuItem onSelect={() => navigate("/settings/profile")}>
          <User /> Profile
        </DropdownMenuItem>
        <DropdownMenuItem onSelect={() => navigate("/settings")}>
          <Settings /> Settings
        </DropdownMenuItem>
        <DropdownMenuItem onSelect={() => navigate("/settings/password")}>
          <KeyRound /> Change password
        </DropdownMenuItem>
        <DropdownMenuSeparator />
        <DropdownMenuLabel>Theme</DropdownMenuLabel>
        <DropdownMenuRadioGroup value={preference} onValueChange={(v) => setPreference(v as ThemePreference)}>
          <DropdownMenuRadioItem value="dark" onSelect={(e) => e.preventDefault()}>
            <Moon /> Dark
          </DropdownMenuRadioItem>
          <DropdownMenuRadioItem value="light" onSelect={(e) => e.preventDefault()}>
            <Sun /> Light
          </DropdownMenuRadioItem>
          <DropdownMenuRadioItem value="system" onSelect={(e) => e.preventDefault()}>
            <Monitor /> System
          </DropdownMenuRadioItem>
        </DropdownMenuRadioGroup>
        <DropdownMenuSeparator />
        <DropdownMenuItem
          destructive
          onSelect={() => {
            logout();
            navigate("/login");
          }}
        >
          <LogOut /> Log out
        </DropdownMenuItem>
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

/** Navigation body shared by the desktop sidebar and the mobile drawer. */
function SidebarBody({ rail, onCollapseToggle }: { rail: boolean; onCollapseToggle?: () => void }) {
  const { name, initials: ini, role } = useDisplayUser();

  return (
    <>
      <div className={cn("flex h-14 shrink-0 items-center gap-2.5", rail ? "justify-center px-0" : "px-4")}>
        <Link
          to="/connections"
          className="flex min-w-0 items-center gap-2.5 rounded-md outline-offset-4"
          aria-label="Fusion CDC home"
        >
          <BrandMark size={26} />
          {!rail && (
            <span className="min-w-0 leading-tight">
              <span className="block truncate text-sm font-semibold tracking-[-0.01em] text-foreground">Fusion CDC</span>
              <span className="block truncate text-xs text-muted-foreground">DCraft</span>
            </span>
          )}
        </Link>
      </div>

      <nav aria-label="Primary" className={cn("scrollbar-none min-h-0 flex-1 overflow-y-auto pb-3", rail ? "px-2.5" : "px-3")}>
        {NAV_GROUPS.map((group, gi) => (
          <div key={group.title} className={cn(gi > 0 && (rail ? "mt-2 border-t border-border-subtle pt-2" : "mt-5"))}>
            {!rail && gi > 0 && <div className="mb-1 px-2.5 text-xs font-medium text-faint">{group.title}</div>}
            <ul className="flex flex-col gap-px">
              {group.items.map((item) => {
                const Icon = item.icon;
                return (
                  <li key={item.to}>
                    <Tooltip content={item.label} side="right" enabled={rail}>
                      <NavLink
                        to={item.to}
                        aria-label={rail ? item.label : undefined}
                        className={({ isActive }) =>
                          cn(
                            "group flex items-center rounded-md text-ui font-medium outline-offset-0 transition-[background-color,color,box-shadow] duration-150",
                            rail ? "mx-auto size-9 justify-center pointer-coarse:size-11" : "h-8 gap-2.5 px-2.5 pointer-coarse:h-11",
                            isActive
                              ? "bg-[var(--nav-active-bg)] text-foreground shadow-[var(--nav-active-shadow)]"
                              : "text-muted-foreground hover:bg-[var(--nav-hover-bg)] hover:text-foreground",
                          )
                        }
                      >
                        {({ isActive }) => (
                          <>
                            <Icon
                              className={cn(
                                "size-4 shrink-0 transition-colors",
                                isActive ? "text-accent-text" : "text-muted-foreground group-hover:text-foreground",
                              )}
                              strokeWidth={isActive ? 2.25 : 2}
                              aria-hidden="true"
                            />
                            {!rail && <span className="truncate">{item.label}</span>}
                          </>
                        )}
                      </NavLink>
                    </Tooltip>
                  </li>
                );
              })}
            </ul>
          </div>
        ))}
      </nav>

      <div
        className={cn(
          "flex shrink-0 items-center gap-1 border-t border-border-subtle py-2.5",
          rail ? "flex-col px-2.5" : "px-3",
        )}
      >
        <AccountMenu side={rail ? "right" : "top"} align={rail ? "end" : "start"}>
          <button
            type="button"
            className={cn(
              "flex min-w-0 items-center gap-2.5 rounded-md text-left transition-colors hover:bg-[var(--nav-hover-bg)] data-[state=open]:bg-[var(--nav-hover-bg)]",
              rail ? "size-9 justify-center" : "h-11 flex-1 px-1.5",
            )}
            aria-label={`Account: ${name}`}
          >
            <span className="flex size-7 shrink-0 items-center justify-center rounded-full bg-primary/16 text-[11px] font-semibold text-accent-text">
              {ini}
            </span>
            {!rail && (
              <>
                <span className="min-w-0 flex-1 leading-tight">
                  <span className="block truncate text-ui font-medium text-foreground">{name}</span>
                  {role && <span className="block truncate text-xs capitalize text-muted-foreground">{role}</span>}
                </span>
                <ChevronsUpDown className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
              </>
            )}
          </button>
        </AccountMenu>
        {onCollapseToggle && (
          <Tooltip content={rail ? "Expand sidebar" : "Collapse sidebar"} side="right">
            <button
              type="button"
              onClick={onCollapseToggle}
              aria-label={rail ? "Expand sidebar" : "Collapse sidebar"}
              className="relative hit-area flex size-9 shrink-0 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-[var(--nav-hover-bg)] hover:text-foreground"
            >
              {rail ? <PanelLeftOpen className="size-4" /> : <PanelLeftClose className="size-4" />}
            </button>
          </Tooltip>
        )}
      </div>
    </>
  );
}

/**
 * Persistent sidebar for >=768px: full width (248px) on >=1024 unless
 * collapsed; always the 60px icon rail on 768-1023.
 */
export function Sidebar() {
  const collapsed = useUIStore((s) => s.sidebarCollapsed);
  const toggleSidebar = useUIStore((s) => s.toggleSidebar);
  const lg = useBreakpoint("lg");
  const rail = !lg || collapsed;

  return (
    <aside
      aria-label="Sidebar"
      className={cn(
        "fixed inset-y-0 left-0 z-[var(--z-sticky)] hidden flex-col border-r border-border bg-sidebar md:flex",
        "transition-[width] duration-200 ease-out",
        rail ? "w-[var(--sidebar-rail-w)]" : "w-[var(--sidebar-w)]",
      )}
    >
      <SidebarBody rail={rail} onCollapseToggle={lg ? toggleSidebar : undefined} />
    </aside>
  );
}

/** Off-canvas navigation drawer for <768px. Open state lives in ui-store; closes on route change. */
export function MobileNav() {
  const open = useUIStore((s) => s.mobileNavOpen);
  const setOpen = useUIStore((s) => s.setMobileNavOpen);
  const md = useBreakpoint("md");
  const { pathname } = useLocation();

  useEffect(() => {
    setOpen(false);
  }, [pathname, setOpen]);

  useEffect(() => {
    if (md) setOpen(false);
  }, [md, setOpen]);

  return (
    <Sheet open={open && !md} onOpenChange={setOpen}>
      <SheetContent side="left" className="w-[min(18rem,calc(100vw-3rem))] bg-sidebar" aria-describedby={undefined}>
        <SheetTitle className="sr-only">Navigation</SheetTitle>
        <SheetDescription className="sr-only">Primary navigation</SheetDescription>
        <SidebarBody rail={false} />
      </SheetContent>
    </Sheet>
  );
}
