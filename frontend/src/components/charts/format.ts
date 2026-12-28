import { formatDuration } from "@/lib/utils";

/** "< 1 s", "42 s", "1h 30m". */
export function formatAge(seconds: number): string {
  if (seconds < 1) return "< 1 s";
  return seconds < 60 ? `${Math.round(seconds)} s` : formatDuration(Math.round(seconds));
}
