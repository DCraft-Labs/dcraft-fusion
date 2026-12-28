import { format } from "date-fns";

/** "just now", "42s ago", "5m ago", "3h ago", "2d ago", then a short date. Future: "in 5m". */
export function formatRelative(date: Date, now = Date.now()): string {
  const diff = Math.round((now - date.getTime()) / 1000);
  const future = diff < 0;
  const s = Math.abs(diff);
  const wrap = (v: string) => (future ? `in ${v}` : `${v} ago`);
  if (s < 10) return future ? "in a moment" : "just now";
  if (s < 60) return wrap(`${s}s`);
  const m = Math.floor(s / 60);
  if (m < 60) return wrap(`${m}m`);
  const h = Math.floor(m / 60);
  if (h < 24) return wrap(`${h}h`);
  const d = Math.floor(h / 24);
  if (d < 30) return wrap(`${d}d`);
  return format(date, new Date().getFullYear() === date.getFullYear() ? "MMM d" : "MMM d, yyyy");
}

/** A point in time in full, in the time zone of this browser, which it names: "26 Dec 2026, 21:51:04 GMT+5:30". */
export const formatExact = (at: string | number | Date) => format(new Date(at), "d MMM yyyy, HH:mm:ss O");
