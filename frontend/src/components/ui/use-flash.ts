import { useEffect, useRef, useState } from "react";

/**
 * Returns a key that increments whenever `value` changes after mount. Use it
 * as the React `key` of an element carrying the `fx-flash` class so the
 * highlight replays on every live update (and never on first render).
 */
export function useFlashKey(value: unknown, enabled = true): number {
  const prev = useRef(value);
  const [key, setKey] = useState(0);
  useEffect(() => {
    if (!enabled) return;
    const changed =
      typeof value === "object" && value !== null ? false : !Object.is(prev.current, value);
    prev.current = value;
    if (changed) setKey((k) => k + 1);
  }, [value, enabled]);
  return key;
}
