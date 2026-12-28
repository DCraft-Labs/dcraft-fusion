import { useEffect, useState } from "react";
import { formatRelative, formatExact } from "@/lib/relative";
import { cn } from "@/lib/utils";

type DateInput = string | number | Date | null | undefined;

function toDate(v: DateInput): Date | null {
  if (v === null || v === undefined || v === "") return null;
  const d = v instanceof Date ? v : new Date(v);
  return Number.isNaN(d.getTime()) ? null : d;
}

interface RelativeTimeProps {
  date: DateInput;
  /** Shown when the date is missing or invalid. */
  fallback?: React.ReactNode;
  /** Re-render interval in ms (default 30s). */
  refreshMs?: number;
  className?: string;
}

/** Relative timestamp ("2m ago") with the absolute time in the tooltip and <time dateTime>. */
export function RelativeTime({ date, fallback = "Never", refreshMs = 30_000, className }: RelativeTimeProps) {
  const d = toDate(date);
  const [, tick] = useState(0);
  useEffect(() => {
    if (!d) return;
    const id = window.setInterval(() => tick((n) => n + 1), refreshMs);
    return () => window.clearInterval(id);
  }, [d?.getTime(), refreshMs]); // eslint-disable-line react-hooks/exhaustive-deps

  if (!d) return <span className={cn("text-faint", className)}>{fallback}</span>;
  return (
    <time dateTime={d.toISOString()} title={formatExact(d)} className={cn("num whitespace-nowrap", className)}>
      {formatRelative(d)}
    </time>
  );
}
