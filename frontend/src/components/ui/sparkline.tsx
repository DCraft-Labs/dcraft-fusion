import { useId, useMemo } from "react";
import { cn } from "@/lib/utils";

interface SparklineProps {
  data: Array<number | null | undefined>;
  /** 1 = cyan, 2 = iris, 3 = magenta (flow palette), or any CSS color. Default 1. */
  color?: 1 | 2 | 3 | string;
  /** Soft area under the line. Default true. */
  fill?: boolean;
  /** Dot on the latest value. Default true. */
  showLast?: boolean;
  strokeWidth?: number;
  /** Fix the y-domain (defaults to the data's min/max). */
  min?: number;
  max?: number;
  /** Size the box with classes (default h-7 w-24); the line stretches to fit. */
  className?: string;
  /** Accessible summary, e.g. "Events per minute, last hour". Omit for decorative use. */
  "aria-label"?: string;
}

/** Monotone cubic path (no overshoot) through points in a 0..100 box. */
function monotonePath(pts: Array<[number, number]>): string {
  const n = pts.length;
  if (n === 0) return "";
  if (n === 1) return `M${pts[0][0]},${pts[0][1]}`;
  const dx: number[] = [];
  const m: number[] = [];
  for (let i = 0; i < n - 1; i++) {
    dx.push(pts[i + 1][0] - pts[i][0]);
    m.push((pts[i + 1][1] - pts[i][1]) / (dx[i] || 1));
  }
  const t: number[] = [m[0]];
  for (let i = 1; i < n - 1; i++) {
    t.push(m[i - 1] * m[i] <= 0 ? 0 : (3 * (dx[i - 1] + dx[i])) / ((2 * dx[i] + dx[i - 1]) / m[i - 1] + (dx[i] + 2 * dx[i - 1]) / m[i]));
  }
  t.push(m[n - 2]);
  let d = `M${pts[0][0]},${pts[0][1]}`;
  for (let i = 0; i < n - 1; i++) {
    const h = dx[i] / 3;
    d += ` C${pts[i][0] + h},${pts[i][1] + h * t[i]} ${pts[i + 1][0] - h},${pts[i + 1][1] - h * t[i + 1]} ${pts[i + 1][0]},${pts[i + 1][1]}`;
  }
  return d;
}

/** Tiny axis-free trend line for live metrics. Uses the --flow-* palette. */
export function Sparkline({
  data,
  color = 1,
  fill = true,
  showLast = true,
  strokeWidth = 1.5,
  min,
  max,
  className,
  "aria-label": ariaLabel,
}: SparklineProps) {
  const gid = `spark-${useId().replace(/[^a-zA-Z0-9_-]/g, "")}`;
  const stroke = typeof color === "number" ? `var(--flow-${color})` : color;

  const { line, area, last } = useMemo(() => {
    const values = data.map((v) => (typeof v === "number" && Number.isFinite(v) ? v : null));
    const known = values.filter((v): v is number => v !== null);
    if (known.length < 2) return { line: "", area: "", last: null as null | [number, number] };
    const lo = min ?? Math.min(...known);
    const hi = max ?? Math.max(...known);
    const span = hi - lo || 1;
    const pad = 8;
    const pts: Array<[number, number]> = [];
    values.forEach((v, i) => {
      if (v === null) return;
      const x = (i / (values.length - 1)) * 100;
      const y = hi === lo ? 50 : pad + (1 - (v - lo) / span) * (100 - pad * 2);
      pts.push([x, y]);
    });
    const d = monotonePath(pts);
    const a = `${d} L${pts[pts.length - 1][0]},100 L${pts[0][0]},100 Z`;
    return { line: d, area: a, last: pts[pts.length - 1] };
  }, [data, min, max]);

  return (
    <div
      className={cn("relative h-7 w-24 shrink-0", className)}
      role={ariaLabel ? "img" : undefined}
      aria-label={ariaLabel}
      aria-hidden={ariaLabel ? undefined : true}
    >
      <svg className="absolute inset-0 size-full overflow-visible" viewBox="0 0 100 100" preserveAspectRatio="none">
        {line ? (
          <>
            {fill && (
              <>
                <defs>
                  <linearGradient id={gid} x1="0" y1="0" x2="0" y2="1">
                    <stop offset="0%" stopColor={stroke} stopOpacity="0.28" />
                    <stop offset="100%" stopColor={stroke} stopOpacity="0" />
                  </linearGradient>
                </defs>
                <path d={area} fill={`url(#${gid})`} stroke="none" />
              </>
            )}
            <path
              d={line}
              fill="none"
              stroke={stroke}
              strokeWidth={strokeWidth}
              strokeLinecap="round"
              strokeLinejoin="round"
              vectorEffect="non-scaling-stroke"
            />
          </>
        ) : (
          <line
            x1="0"
            y1="50"
            x2="100"
            y2="50"
            stroke="var(--border-strong)"
            strokeWidth="1"
            strokeDasharray="2 3"
            vectorEffect="non-scaling-stroke"
          />
        )}
      </svg>
      {showLast && last && (
        <span
          className="absolute size-1.5 -translate-x-1/2 -translate-y-1/2 rounded-full"
          style={{ left: `${last[0]}%`, top: `${last[1]}%`, backgroundColor: stroke }}
        />
      )}
    </div>
  );
}
