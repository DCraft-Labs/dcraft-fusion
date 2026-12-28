import { useState } from "react";

/**
 * Runs `run` while rendering, at first and whenever a value of `on` changed. For state that follows from
 * loaded data, such as a form that is filled from the server: the screen never shows the old state in between.
 * `run` may only set state of the calling component.
 */
export function useWhenChanged(on: readonly unknown[], run: () => void) {
  const [seen, setSeen] = useState<readonly unknown[] | null>(null);
  if (seen && seen.every((value, i) => Object.is(value, on[i]))) return;
  setSeen(on);
  run();
}
