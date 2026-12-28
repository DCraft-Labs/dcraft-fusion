import { useId } from "react";
import { Area, ComposedChart, CartesianGrid, Line, ResponsiveContainer, Tooltip, XAxis, YAxis } from "recharts";
import { useBreakpoint } from "@/components/ui/use-media-query";
import { Skeleton } from "@/components/ui/skeleton";
import { cn } from "@/lib/utils";

export interface LivePoint {
  t: number;
  [key: string]: number | null;
}

export interface LiveSeries {
  key: string;
  label: string;
  /** Flow palette slot. */
  color: 1 | 2 | 3;
  format: (v: number) => string;
  /** Draw as filled area on the left axis (default) or a line on the right axis. */
  kind?: "area" | "line";
}

interface LiveChartProps {
  data: LivePoint[];
  series: LiveSeries[];
  height?: number;
  className?: string;
  "aria-label": string;
}

const clock = (t: number) => new Date(t).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" });

/**
 * Small live chart fed by client-side samples. Flow colors only, hairline grid,
 * fewer ticks on narrow screens. Shows a skeleton until there are two samples.
 */
export function LiveChart({ data, series, height = 220, className, "aria-label": ariaLabel }: LiveChartProps) {
  const desktop = useBreakpoint("md");
  const gid = useId().replace(/[^a-zA-Z0-9_-]/g, "");
  const latest = data[data.length - 1];
  const hasRight = series.some((s) => s.kind === "line");

  return (
    <figure className={cn("min-w-0", className)} aria-label={ariaLabel}>
      <figcaption className="mb-3 flex flex-wrap items-center gap-x-5 gap-y-1.5 text-ui">
        {series.map((s) => {
          const v = latest?.[s.key];
          return (
            <span key={s.key} className="inline-flex items-center gap-2 text-muted-foreground">
              <span
                aria-hidden="true"
                className={cn("inline-block w-3 rounded-full", s.kind === "line" ? "h-0.5" : "h-2")}
                style={{ backgroundColor: `var(--flow-${s.color})` }}
              />
              {s.label}
              <span className="num font-medium text-foreground">{typeof v === "number" ? s.format(v) : "—"}</span>
            </span>
          );
        })}
      </figcaption>
      {data.length < 2 ? (
        <div className="relative" style={{ height }}>
          <Skeleton className="absolute inset-0 rounded-md opacity-60" />
          <p className="absolute inset-0 flex items-center justify-center text-ui text-muted-foreground">
            Collecting samples…
          </p>
        </div>
      ) : (
        <div style={{ height }} aria-hidden="true">
          <ResponsiveContainer width="100%" height="100%">
            <ComposedChart data={data} margin={{ top: 4, right: hasRight ? 0 : 4, bottom: 0, left: 0 }}>
              <defs>
                {series.map((s) => (
                  <linearGradient key={s.key} id={`${gid}-${s.key}`} x1="0" y1="0" x2="0" y2="1">
                    <stop offset="0%" stopColor={`var(--flow-${s.color})`} stopOpacity={0.28} />
                    <stop offset="100%" stopColor={`var(--flow-${s.color})`} stopOpacity={0} />
                  </linearGradient>
                ))}
              </defs>
              <CartesianGrid vertical={false} stroke="var(--border-subtle)" />
              <XAxis
                dataKey="t"
                type="number"
                scale="time"
                domain={["dataMin", "dataMax"]}
                tickFormatter={clock}
                tickCount={desktop ? 6 : 3}
                minTickGap={desktop ? 32 : 48}
                tick={{ fill: "var(--text-faint)", fontSize: 11 }}
                tickLine={false}
                axisLine={{ stroke: "var(--border)" }}
              />
              {(["left", "right"] as const).map((side) => {
                const s = series.find((x) => (side === "right") === (x.kind === "line"));
                return (
                  <YAxis
                    key={side}
                    yAxisId={side}
                    orientation={side}
                    hide={!desktop || !s}
                    width={52}
                    tickCount={4}
                    allowDecimals={false}
                    tickFormatter={(v: number) => (s ? s.format(v) : String(v))}
                    tick={{ fill: "var(--text-faint)", fontSize: 11 }}
                    tickLine={false}
                    axisLine={false}
                  />
                );
              })}
              <Tooltip
                cursor={{ stroke: "var(--border-strong)" }}
                labelFormatter={(t) => clock(Number(t))}
                formatter={(value, name) => {
                  const s = series.find((x) => x.key === name);
                  return [typeof value === "number" && s ? s.format(value) : String(value), s?.label ?? String(name)];
                }}
                contentStyle={{
                  background: "var(--surface-2)",
                  border: "1px solid var(--border)",
                  borderRadius: 8,
                  fontSize: 12,
                  color: "var(--text)",
                }}
                labelStyle={{ color: "var(--text-muted)" }}
              />
              {series.map((s) =>
                s.kind === "line" ? (
                  <Line
                    key={s.key}
                    yAxisId="right"
                    dataKey={s.key}
                    type="monotone"
                    stroke={`var(--flow-${s.color})`}
                    strokeWidth={1.5}
                    dot={false}
                    isAnimationActive={false}
                  />
                ) : (
                  <Area
                    key={s.key}
                    yAxisId="left"
                    dataKey={s.key}
                    type="monotone"
                    stroke={`var(--flow-${s.color})`}
                    strokeWidth={1.5}
                    fill={`url(#${gid}-${s.key})`}
                    dot={false}
                    isAnimationActive={false}
                  />
                ),
              )}
            </ComposedChart>
          </ResponsiveContainer>
        </div>
      )}
    </figure>
  );
}
