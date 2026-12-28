import { type ClassValue, clsx } from "clsx";
import { extendTailwindMerge } from "tailwind-merge";

/* Teach tailwind-merge the custom theme tokens so e.g. `text-ui` (a size)
 * doesn't cancel `text-foreground` (a color). */
const twMerge = extendTailwindMerge({
  extend: {
    classGroups: {
      "font-size": [{ text: ["ui"] }],
    },
  },
});

export function cn(...inputs: ClassValue[]) {
  return twMerge(clsx(inputs));
}

/** Copy text to the clipboard; falls back to execCommand outside secure contexts. */
export async function copyToClipboard(text: string): Promise<boolean> {
  try {
    if (navigator.clipboard && window.isSecureContext) {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch {
    /* fall through to the legacy path */
  }
  try {
    const el = document.createElement("textarea");
    el.value = text;
    el.setAttribute("readonly", "");
    el.style.position = "fixed";
    el.style.opacity = "0";
    document.body.appendChild(el);
    el.select();
    const ok = document.execCommand("copy");
    document.body.removeChild(el);
    return ok;
  } catch {
    return false;
  }
}

const isNum = (v: unknown): v is number => typeof v === "number" && Number.isFinite(v);

/** 1234 -> "1,234"; null/undefined/NaN -> fallback. */
export function formatNumber(v: number | null | undefined, fallback = "—"): string {
  return isNum(v) ? v.toLocaleString("en-US") : fallback;
}

/** 1234 -> "1.2K", 3_400_000 -> "3.4M". Exact below 10,000 unless `alwaysCompact`. */
export function formatCompact(v: number | null | undefined, fallback = "—", alwaysCompact = false): string {
  if (!isNum(v)) return fallback;
  if (!alwaysCompact && Math.abs(v) < 10_000) return v.toLocaleString("en-US");
  return new Intl.NumberFormat("en-US", { notation: "compact", maximumFractionDigits: 1 }).format(v);
}

/** Bytes -> "512 B", "1.4 MB", "2.1 GB". */
export function formatBytes(v: number | null | undefined, fallback = "—"): string {
  if (!isNum(v)) return fallback;
  const units = ["B", "KB", "MB", "GB", "TB", "PB"];
  let n = Math.abs(v);
  let i = 0;
  while (n >= 1024 && i < units.length - 1) {
    n /= 1024;
    i++;
  }
  return `${v < 0 ? "-" : ""}${n >= 100 || i === 0 ? Math.round(n) : n.toFixed(1)} ${units[i]}`;
}

/** Seconds -> "420 ms", "3.2 s", "4m 12s", "2h 5m", "3d 4h". */
export function formatDuration(seconds: number | null | undefined, fallback = "—"): string {
  if (!isNum(seconds)) return fallback;
  const s = Math.abs(seconds);
  if (s < 1) return `${Math.round(s * 1000)} ms`;
  if (s < 60) return `${s < 10 ? s.toFixed(1) : Math.round(s)} s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m ${Math.round(s % 60)}s`;
  const h = Math.floor(m / 60);
  if (h < 24) return `${h}h ${m % 60}m`;
  const d = Math.floor(h / 24);
  return `${d}d ${h % 24}h`;
}

/** Rate per second -> "1,240/s" or "3.1K/s". */
export function formatRate(perSecond: number | null | undefined, fallback = "—", unit = "/s"): string {
  if (!isNum(perSecond)) return fallback;
  const v = perSecond < 10 && perSecond % 1 !== 0 ? perSecond.toFixed(1) : formatCompact(Math.round(perSecond));
  return `${v}${unit}`;
}
