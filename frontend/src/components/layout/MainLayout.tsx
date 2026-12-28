import { Outlet, Navigate, useLocation } from "react-router-dom";
import { Suspense, useEffect, useState } from "react";
import { useIsFetching } from "@tanstack/react-query";
import { Sidebar, MobileNav } from "./Sidebar";
import { TopBar } from "./TopBar";
import { PageSkeleton } from "./PageSkeleton";
import { ErrorBoundary } from "@/components/ErrorBoundary";
import { useUIStore } from "@/stores/ui-store";
import { useAuthStore } from "@/stores/auth-store";
import { cn } from "@/lib/utils";
import { useResourceConfig } from "@/hooks/use-resource-config";
import { CommandPalette } from "@/components/command-palette/CommandPalette";

const RESOURCE_CONFIG_PATH = "/resource-config";

/**
 * 1px loading bar under the top edge while a page waits for its first data
 * (queries with no cached data). Background refetches of live data don't
 * trigger it. Appears only after 200ms so fast loads stay quiet.
 */
function DataLoadingBar() {
  const pending = useIsFetching({ predicate: (q) => q.state.data === undefined });
  const waiting = pending > 0;
  const [visible, setVisible] = useState(false);
  useEffect(() => {
    if (!waiting) return;
    const t = window.setTimeout(() => setVisible(true), 200);
    return () => {
      window.clearTimeout(t);
      setVisible(false);
    };
  }, [waiting]);

  return (
    <div
      aria-hidden="true"
      className={cn(
        "pointer-events-none fixed inset-x-0 top-0 z-[var(--z-overlay)] h-0.5 overflow-hidden transition-opacity duration-200",
        visible ? "opacity-100" : "opacity-0",
      )}
    >
      {visible && (
        <div
          className="h-full w-1/3 rounded-full bg-primary"
          style={{ animation: "fx-indeterminate 1.1s var(--ease-in-out) infinite" }}
        />
      )}
    </div>
  );
}

export function MainLayout() {
  const collapsed = useUIStore((s) => s.sidebarCollapsed);
  const isAuthenticated = useAuthStore((s) => s.isAuthenticated);
  const user = useAuthStore((s) => s.user);
  const loadUser = useAuthStore((s) => s.loadUser);
  const location = useLocation();

  // After a refresh with a persisted token, load the profile so role-gated UI works without re-login.
  useEffect(() => {
    if (isAuthenticated && !user) {
      loadUser();
    }
  }, [isAuthenticated, user, loadUser]);

  // Resource-aware admission control: until the compute pool is configured, send
  // administrators to the Resource Config page. Nobody else can save it. The query key
  // ("resource-config") matches ResourceConfigPage so saving there lifts the gate.
  const { data: resourceConfig, isLoading: resourceConfigLoading } = useResourceConfig({
    enabled: isAuthenticated,
  });

  // Only an actual "not configured" answer redirects; a failed request leaves
  // resourceConfig undefined, and the user stays where they are.
  const resourceConfigRequired =
    isAuthenticated && !!user?.is_superuser && !resourceConfigLoading && resourceConfig?.resource_configured === false;
  const onResourceConfigPage = location.pathname === RESOURCE_CONFIG_PATH;

  return (
    <div className="min-h-dvh bg-background text-foreground">
      <a
        href="#main"
        className="sr-only focus:not-sr-only focus:fixed focus:left-3 focus:top-3 focus:z-[var(--z-toast)] focus:rounded-md focus:bg-surface-2 focus:px-3 focus:py-2 focus:text-ui focus:font-medium focus:shadow-[var(--shadow-pop)]"
      >
        Skip to content
      </a>
      <DataLoadingBar />
      <Sidebar />
      <MobileNav />
      <div
        className={cn(
          "flex min-h-dvh min-w-0 flex-col transition-[padding] duration-200 ease-out",
          // Fit pages (<Page fit>) are exactly one viewport tall. Below 540px of
          // height (landscape phones) panels would be unusable, so the page scrolls.
          "[@media(min-height:540px)]:has-[[data-page-fit]]:h-dvh",
          "md:pl-[var(--sidebar-rail-w)]",
          !collapsed && "lg:pl-[var(--sidebar-w)]",
        )}
      >
        <TopBar />
        <main
          id="main"
          tabIndex={-1}
          className="min-w-0 flex-1 overflow-x-clip outline-none has-[[data-page-fit]]:flex has-[[data-page-fit]]:min-h-0 has-[[data-page-fit]]:flex-col"
        >
          <div className="mx-auto w-full min-w-0 max-w-[var(--content-max)] px-4 pb-10 pt-5 md:px-6 md:pt-6 lg:px-8 lg:pt-8 has-[[data-page-fit]]:flex has-[[data-page-fit]]:min-h-0 has-[[data-page-fit]]:flex-1 has-[[data-page-fit]]:flex-col has-[[data-page-fit]]:px-3 has-[[data-page-fit]]:py-2.5 md:has-[[data-page-fit]]:px-6 md:has-[[data-page-fit]]:py-3 lg:has-[[data-page-fit]]:px-6 lg:has-[[data-page-fit]]:py-4">
            <ErrorBoundary>
              {resourceConfigRequired && !onResourceConfigPage ? (
                <Navigate to={RESOURCE_CONFIG_PATH} replace />
              ) : (
                <Suspense fallback={<PageSkeleton />}>
                  <Outlet />
                </Suspense>
              )}
            </ErrorBoundary>
          </div>
        </main>
      </div>
      <CommandPalette />
    </div>
  );
}
