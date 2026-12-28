import { create } from "zustand";

/**
 * Open/closed state for the command palette (⌘K / Ctrl+K). Kept as a tiny
 * standalone store (not under stores/) so any control — the top-bar search
 * button, a keyboard shortcut — can open it.
 */
interface PaletteState {
  open: boolean;
  setOpen: (open: boolean) => void;
  toggle: () => void;
}

export const useCommandPalette = create<PaletteState>((set) => ({
  open: false,
  setOpen: (open) => set({ open }),
  toggle: () => set((s) => ({ open: !s.open })),
}));
