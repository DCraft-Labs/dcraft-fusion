import { create } from "zustand";

const COLLAPSE_KEY = "fusion-sidebar-collapsed";

function readCollapsed(): boolean {
  try {
    return typeof window !== "undefined" && localStorage.getItem(COLLAPSE_KEY) === "1";
  } catch {
    return false;
  }
}

function writeCollapsed(v: boolean) {
  try {
    localStorage.setItem(COLLAPSE_KEY, v ? "1" : "0");
  } catch {
    /* storage unavailable */
  }
}

interface UIState {
  /** Desktop (>=1024px) sidebar collapsed to the icon rail. Persisted. */
  sidebarCollapsed: boolean;
  toggleSidebar: () => void;
  setSidebarCollapsed: (collapsed: boolean) => void;
  /** Off-canvas navigation drawer on <768px. */
  mobileNavOpen: boolean;
  setMobileNavOpen: (open: boolean) => void;
  /** @deprecated theme lives in stores/theme-store.ts; kept for compatibility. */
  theme: "light" | "dark";
  /** @deprecated use useThemeStore().setPreference. */
  setTheme: (theme: "light" | "dark") => void;
}

export const useUIStore = create<UIState>((set) => ({
  sidebarCollapsed: readCollapsed(),
  toggleSidebar: () =>
    set((s) => {
      writeCollapsed(!s.sidebarCollapsed);
      return { sidebarCollapsed: !s.sidebarCollapsed };
    }),
  setSidebarCollapsed: (collapsed) => {
    writeCollapsed(collapsed);
    set({ sidebarCollapsed: collapsed });
  },
  mobileNavOpen: false,
  setMobileNavOpen: (open) => set({ mobileNavOpen: open }),
  theme: "dark",
  setTheme: (theme) => set({ theme }),
}));
