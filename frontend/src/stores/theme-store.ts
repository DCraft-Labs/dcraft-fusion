import { create } from "zustand";

/**
 * Theme store. Preference is "dark" | "light" | "system" and is persisted to
 * localStorage under "fusion-theme", the same key the no-FOUC script in
 * index.html reads before first paint. `resolved` is the concrete theme after
 * resolving "system" against prefers-color-scheme. Applying a theme toggles the
 * `.theme-dark` / `.theme-light` class on <html> and sets color-scheme.
 */

export type ThemePreference = "dark" | "light" | "system";
export type ResolvedTheme = "dark" | "light";

const STORAGE_KEY = "fusion-theme";
const hasDOM = typeof window !== "undefined" && typeof document !== "undefined";

function systemTheme(): ResolvedTheme {
  return hasDOM && window.matchMedia("(prefers-color-scheme: dark)").matches
    ? "dark"
    : "light";
}

function resolve(pref: ThemePreference): ResolvedTheme {
  return pref === "system" ? systemTheme() : pref;
}

function applyTheme(resolved: ResolvedTheme) {
  if (!hasDOM) return;
  const root = document.documentElement;
  root.classList.remove("theme-dark", "theme-light");
  root.classList.add(`theme-${resolved}`);
  root.style.colorScheme = resolved;
  root.style.backgroundColor = resolved === "dark" ? "#0e0e13" : "#fafafc";
  const meta = document.querySelectorAll<HTMLMetaElement>('meta[name="theme-color"]');
  meta.forEach((m) => m.setAttribute("content", resolved === "dark" ? "#0e0e13" : "#fafafc"));
}

function readPreference(): ThemePreference {
  if (!hasDOM) return "dark";
  const v = localStorage.getItem(STORAGE_KEY);
  return v === "dark" || v === "light" || v === "system" ? v : "dark";
}

interface ThemeState {
  preference: ThemePreference;
  resolved: ResolvedTheme;
  setPreference: (p: ThemePreference) => void;
  /** Cycle dark → light → system, used by the top-bar toggle. */
  cycle: () => void;
}

const initialPreference = readPreference();
const initialResolved = resolve(initialPreference);

export const useThemeStore = create<ThemeState>((set, get) => ({
  preference: initialPreference,
  resolved: initialResolved,
  setPreference: (p) => {
    if (hasDOM) localStorage.setItem(STORAGE_KEY, p);
    const resolved = resolve(p);
    applyTheme(resolved);
    set({ preference: p, resolved });
  },
  cycle: () => {
    const order: ThemePreference[] = ["dark", "light", "system"];
    const next = order[(order.indexOf(get().preference) + 1) % order.length];
    get().setPreference(next);
  },
}));

// Re-apply once on load so the store and the pre-paint class agree, and keep
// "system" in sync when the OS theme changes.
if (hasDOM) {
  applyTheme(initialResolved);
  window
    .matchMedia("(prefers-color-scheme: dark)")
    .addEventListener("change", () => {
      if (useThemeStore.getState().preference === "system") {
        const resolved = systemTheme();
        applyTheme(resolved);
        useThemeStore.setState({ resolved });
      }
    });
}
