/* eslint-disable react-hooks/immutability -- wrapping the router's history is what makes the guard work */
import { useContext, useEffect, useRef, useState, type ReactNode } from "react";
import { UNSAFE_NavigationContext, useLocation, type To } from "react-router-dom";
import { formatApiDetail } from "@/lib/api-errors";
import { Button } from "@/components/ui/button";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";

interface GuardOptions {
  title?: string;
  description?: ReactNode;
  leaveLabel?: string;
  /** Offered when leaving would otherwise keep a record already saved on the server. */
  discard?: { label: string; run: () => Promise<unknown> };
}

type Navigate = (to: To, ...rest: unknown[]) => void;

/**
 * Listeners on `window` run in the order they were added, so this one has to be added
 * before the router mounts to be able to hold Back/Forward away from it. App.tsx imports
 * this module for that reason.
 */
let popGuard: ((e: PopStateEvent) => void) | null = null;
window.addEventListener("popstate", (e) => popGuard?.(e));

/**
 * Warns before unsaved work is lost: tab close and reload (beforeunload), in-app links and
 * `navigate()`, and the browser Back/Forward buttons.
 *
 * `useBlocker` needs a data router and the app uses `<BrowserRouter>`, so this wraps the
 * router's history object while the form is dirty.
 *
 * Render `dialog`, and wrap navigation that follows a successful save in `bypass()`.
 */
export function useUnsavedGuard(dirty: boolean, options: GuardOptions = {}) {
  const { navigator } = useContext(UNSAFE_NavigationContext);
  const { pathname } = useLocation();
  const bypassing = useRef(false);
  const [pending, setPending] = useState<(() => void) | null>(null);
  const [discarding, setDiscarding] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    bypassing.current = false;
  }, [pathname]);

  useEffect(() => {
    if (!dirty) return;
    const history = navigator as unknown as { push: Navigate; replace: Navigate };
    const { push, replace } = history;
    let index: unknown = window.history.state?.idx;
    let restoring = false;

    const wrap =
      (original: Navigate): Navigate =>
      (to, ...rest) => {
        const target = typeof to === "string" ? to.split(/[?#]/)[0] : to.pathname;
        if (!bypassing.current && target && target !== window.location.pathname) {
          setPending(() => () => original(to, ...rest));
          return;
        }
        original(to, ...rest);
        index = window.history.state?.idx;
      };

    const onPopState = (e: PopStateEvent) => {
      if (restoring) {
        restoring = false;
        e.stopImmediatePropagation();
        return;
      }
      const next: unknown = e.state?.idx;
      if (bypassing.current || typeof index !== "number" || typeof next !== "number" || next === index) return;
      const delta = next - index;
      e.stopImmediatePropagation();
      restoring = true;
      window.history.go(-delta);
      setPending(() => () => window.history.go(delta));
    };

    const onBeforeUnload = (e: BeforeUnloadEvent) => {
      if (bypassing.current) return;
      e.preventDefault();
      e.returnValue = "";
    };

    history.push = wrap(push);
    history.replace = wrap(replace);
    popGuard = onPopState;
    window.addEventListener("beforeunload", onBeforeUnload);
    return () => {
      history.push = push;
      history.replace = replace;
      popGuard = null;
      window.removeEventListener("beforeunload", onBeforeUnload);
    };
  }, [dirty, navigator]);

  /** Navigate without asking (after a save, or an explicit discard). */
  const bypass = (go: () => void) => {
    bypassing.current = true;
    go();
  };

  const close = () => {
    setPending(null);
    setError(null);
  };

  const leave = () => {
    const go = pending;
    close();
    if (go) bypass(go);
  };

  const discardAndLeave = async () => {
    setDiscarding(true);
    setError(null);
    try {
      await options.discard?.run();
      leave();
    } catch (err) {
      setError(formatApiDetail(err));
    } finally {
      setDiscarding(false);
    }
  };

  const dialog = (
    <Dialog open={pending !== null} onOpenChange={(open) => !open && !discarding && close()}>
      <DialogContent className="max-w-md">
        <DialogHeader>
          <DialogTitle>{options.title ?? "Leave without saving?"}</DialogTitle>
          <DialogDescription>{options.description ?? "Your unsaved changes on this page will be lost."}</DialogDescription>
        </DialogHeader>
        {error && (
          <InlineAlert tone="error" title="Could not delete">
            {error}
          </InlineAlert>
        )}
        <DialogFooter>
          <Button type="button" variant="outline" onClick={close} disabled={discarding}>
            Stay on page
          </Button>
          {options.discard && (
            <Button type="button" variant="destructive" onClick={discardAndLeave} loading={discarding}>
              {options.discard.label}
            </Button>
          )}
          <Button type="button" variant={options.discard ? "default" : "destructive"} onClick={leave} disabled={discarding}>
            {options.leaveLabel ?? "Discard changes"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );

  return { bypass, dialog };
}
