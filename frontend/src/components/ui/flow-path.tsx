import { useId, type ReactNode } from "react";
import { Link } from "react-router-dom";
import { Shuffle } from "lucide-react";
import { cn } from "@/lib/utils";
import type { StatusKind } from "@/lib/status";
import { useConnector } from "@/pages/connect/api";
import { SystemIcon } from "@/pages/connect/SystemIcon";
import { CONNECTOR_LABEL, connectorKind } from "./connector-kind";

export type FlowState = "live" | "idle" | "paused" | "error";

interface FlowLineProps {
  state?: FlowState;
  orientation?: "horizontal" | "vertical";
  /** Show the arrowhead at the destination end. Default true. */
  arrow?: boolean;
  className?: string;
}

/**
 * The connector line between a source and a destination. `live` draws flow
 * particles moving toward the destination (static under reduced motion).
 */
export function FlowLine({ state = "idle", orientation = "horizontal", arrow = true, className }: FlowLineProps) {
  const gid = `flow-${useId().replace(/[^a-zA-Z0-9_-]/g, "")}`;
  const horizontal = orientation === "horizontal";
  const track = state === "error" ? "var(--status-failed)" : "var(--border-strong)";
  const arrowColor = state === "live" ? "var(--flow-end)" : state === "error" ? "var(--status-failed)" : "var(--text-faint)";
  const line = horizontal
    ? { x1: 0, y1: 5, x2: "100%", y2: 5 }
    : { x1: 5, y1: 0, x2: 5, y2: "100%" };

  return (
    <span
      aria-hidden="true"
      className={cn(
        "flex min-w-0 items-center",
        horizontal ? "h-2.5 flex-row" : "w-2.5 flex-col",
        className,
      )}
    >
      <svg
        className={cn("overflow-visible", horizontal ? "h-2.5 min-w-0 flex-1" : "min-h-0 w-2.5 flex-1")}
        width={horizontal ? "100%" : 10}
        height={horizontal ? 10 : "100%"}
      >
        <defs>
          <linearGradient
            id={gid}
            gradientUnits="userSpaceOnUse"
            x1="0"
            y1="0"
            x2={horizontal ? "100%" : "0"}
            y2={horizontal ? "0" : "100%"}
          >
            <stop offset="0%" stopColor="var(--flow-1)" />
            <stop offset="55%" stopColor="var(--flow-2)" />
            <stop offset="100%" stopColor="var(--flow-end)" />
          </linearGradient>
        </defs>
        <line
          {...line}
          stroke={track}
          strokeOpacity={state === "error" ? 0.55 : 1}
          strokeWidth={1}
          strokeDasharray={state === "paused" ? "3 3" : undefined}
        />
        {state === "live" && (
          <>
            <line {...line} stroke={`url(#${gid})`} strokeOpacity={0.35} strokeWidth={1} />
            <line
              {...line}
              stroke={`url(#${gid})`}
              strokeWidth={2.25}
              strokeLinecap="round"
              strokeDasharray="0.1 7.9"
              style={{ animation: "fx-flow-dash 0.9s linear infinite" }}
            />
          </>
        )}
      </svg>
      {arrow && (
        <svg
          width={horizontal ? 6 : 10}
          height={horizontal ? 10 : 6}
          viewBox={horizontal ? "0 0 6 10" : "0 0 10 6"}
          className="shrink-0"
          fill="none"
          stroke={arrowColor}
          strokeWidth={1.5}
          strokeLinecap="round"
          strokeLinejoin="round"
        >
          {/* A failed line ends in a cross instead of an arrow, so it does not rely on colour. */}
          <path
            d={
              state === "error"
                ? horizontal
                  ? "M1 2.5 5 7.5M5 2.5 1 7.5"
                  : "M2.5 1 7.5 5M7.5 1 2.5 5"
                : horizontal
                  ? "M1 1.5 4.5 5 1 8.5"
                  : "M1.5 1 5 4.5 8.5 1"
            }
          />
        </svg>
      )}
    </span>
  );
}

export interface FlowEndpoint {
  name: string;
  /** connector_type string; drives the icon and the default caption. */
  type?: string | null;
  href?: string;
  /** Second line under the name in the large variant (defaults to the connector label). */
  caption?: ReactNode;
}

interface FlowPathProps {
  source: FlowEndpoint;
  destination: FlowEndpoint;
  /** Number of transforms applied in-flight; shows a chip on the line when > 0. */
  transforms?: number;
  /** Data is flowing right now: animate particles along the line. */
  live?: boolean;
  /** Pipeline status; `failed` draws an error line, `paused`/`draft` a dashed idle line. */
  status?: StatusKind;
  /** `compact` for table rows and lists; `large` for detail headers (stacks vertically < 640px). */
  size?: "compact" | "large";
  className?: string;
}

function flowState(live?: boolean, status?: StatusKind): FlowState {
  if (status === "failed") return "error";
  if (status === "paused" || status === "draft") return "paused";
  return live ? "live" : "idle";
}

function EndpointName({ ep, className }: { ep: FlowEndpoint; className?: string }) {
  if (ep.href) {
    return (
      <Link
        to={ep.href}
        data-no-row-click=""
        className={cn("truncate underline-offset-4 hover:text-foreground hover:underline", className)}
        title={ep.name}
      >
        {ep.name}
      </Link>
    );
  }
  return (
    <span className={cn("truncate", className)} title={ep.name}>
      {ep.name}
    </span>
  );
}

/** Source -> (transforms) -> Destination. The signature visual of the product. */
export function FlowPath({
  source,
  destination,
  transforms = 0,
  live = false,
  status,
  size = "compact",
  className,
}: FlowPathProps) {
  const state = flowState(live, status);
  const summary = `${source.name} to ${destination.name}${transforms > 0 ? `, ${transforms} transform${transforms === 1 ? "" : "s"}` : ""}${state === "live" ? ", streaming" : state === "error" ? ", failed" : ""}`;

  if (size === "compact") {
    return (
      <span className={cn("inline-flex min-w-0 max-w-full items-center gap-2 text-ui text-muted-foreground", className)}>
        <span className="sr-only">{summary}</span>
        <span className="flex min-w-0 shrink items-center gap-1.5" aria-hidden={!source.href}>
          <SystemIcon type={source.type} category="source" framed={false} />
          <EndpointName ep={source} className="text-foreground/90" />
        </span>
        <span className="flex w-10 shrink-0 items-center gap-1 sm:w-12" aria-hidden="true">
          <FlowLine state={state} />
        </span>
        {transforms > 0 && (
          <span
            className="-ml-1 inline-flex h-5 shrink-0 items-center gap-0.5 rounded-full border border-border px-1.5 text-[11px] font-medium text-muted-foreground"
            aria-hidden="true"
            title={`${transforms} transform${transforms === 1 ? "" : "s"}`}
          >
            <Shuffle className="size-3" />
            <span className="num">{transforms}</span>
          </span>
        )}
        <span className="flex min-w-0 shrink items-center gap-1.5" aria-hidden={!destination.href}>
          <SystemIcon type={destination.type} category="destination" framed={false} />
          <EndpointName ep={destination} className="text-foreground/90" />
        </span>
      </span>
    );
  }

  const chip =
    transforms > 0 ? (
      <span className="inline-flex h-6 shrink-0 items-center gap-1 rounded-full border border-border bg-surface-2 px-2.5 text-xs font-medium text-muted-foreground">
        <Shuffle className="size-3.5" aria-hidden="true" />
        <span className="num">{transforms}</span> transform{transforms === 1 ? "" : "s"}
      </span>
    ) : null;

  return (
    <div className={cn("min-w-0", className)}>
      <span className="sr-only">{summary}</span>
      <div className="flex min-w-0 flex-col items-stretch sm:grid sm:grid-cols-[minmax(0,1fr)_minmax(4.5rem,1.1fr)_minmax(0,1fr)] sm:items-center">
        <EndpointNode ep={source} role="Source" />
        <div className="relative flex h-12 items-center pl-6 sm:hidden">
          <FlowLine state={state} orientation="vertical" className="h-full" />
          {chip && <span className="ml-3">{chip}</span>}
        </div>
        <div className="relative hidden h-10 items-center px-2 sm:flex">
          <FlowLine state={state} className="w-full" />
          {chip && <span className="absolute left-1/2 top-1/2 -translate-x-1/2 -translate-y-1/2">{chip}</span>}
        </div>
        <EndpointNode ep={destination} role="Destination" />
      </div>
    </div>
  );
}

function EndpointNode({ ep, role }: { ep: FlowEndpoint; role: "Source" | "Destination" }) {
  const category = role === "Source" ? "source" : "destination";
  const label = useConnector(category, ep.type)?.name ?? CONNECTOR_LABEL[connectorKind(ep.type)];
  return (
    <div className="flex min-w-0 items-center gap-3 rounded-lg border border-border bg-surface-1 px-3 py-2.5">
      <SystemIcon type={ep.type} category={category} size={20} />
      <div className="min-w-0 leading-tight">
        <EndpointName ep={ep} className="block text-sm font-medium text-foreground" />
        <div className="mt-0.5 truncate text-xs text-muted-foreground">
          {ep.caption ?? `${role} · ${label}`}
        </div>
      </div>
    </div>
  );
}
