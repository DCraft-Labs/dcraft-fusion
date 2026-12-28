import { useRef } from "react";

type AutoFocus = ((event: Event) => void) | undefined;

/**
 * Gives the keyboard back to what opened a dialog or sheet. Radix only does that for its own trigger; ours are mostly
 * opened by state, and the keyboard would be lost.
 */
export function useGiveBackFocus(onOpenAutoFocus: AutoFocus, onCloseAutoFocus: AutoFocus) {
  const opener = useRef<Element | null>(null);
  return {
    onOpenAutoFocus: (event: Event) => {
      // An item of a menu is gone when the dialog closes: go back to the button that opened the menu.
      const active = document.activeElement;
      const menu = active?.closest('[role="menu"]');
      opener.current = menu ? document.getElementById(menu.getAttribute("aria-labelledby") ?? "") : active;
      onOpenAutoFocus?.(event);
    },
    onCloseAutoFocus: (event: Event) => {
      onCloseAutoFocus?.(event);
      const to = opener.current;
      // What opened it may be gone, for example the row that was deleted; then Radix decides.
      if (event.defaultPrevented || !(to instanceof HTMLElement) || !to.isConnected || to === document.body) return;
      event.preventDefault();
      to.focus();
    },
  };
}
