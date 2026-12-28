import type { StatusKind } from "@/lib/status";
import { secondsSince, type Activity, type LiveStats } from "@/pages/connections/detail/live-data";

export interface ConnectionItem {
  connection_id: string;
  connection_name: string;
  status: string;
  last_sync_at?: string | null;
  source?: { source_id?: string; source_name?: string; connector_type?: string } | null;
  destination?: { destination_id?: string; destination_name?: string; connector_type?: string } | null;
  streams?: Array<{ transform_overrides?: { transforms?: unknown[] } | null }> | null;
}

export interface PipelineRow {
  conn: ConnectionItem;
  stats?: LiveStats;
  statsFailed: boolean;
  health: { kind: StatusKind; label: string };
  transforms: number;
  activity?: Activity;
  activityNote?: string;
}

/** Problems first. */
export function severity(row: PipelineRow): number {
  const { kind, label } = row.health;
  if (kind === "failed" || label === "Initial load failed") return 0;
  if (kind === "lagging" || kind === "degraded") return 1;
  if (label === "Lag unknown") return 2;
  if (kind === "paused") return 3;
  if (kind === "initial") return 4;
  if (kind === "healthy") return 6;
  return 5;
}

export interface AgeRow {
  key: string;
  connectionId: string;
  label: string;
  sub: string;
  /** null: no commit time known. */
  seconds: number | null;
  failed: boolean;
  kind: StatusKind;
  severity: number;
}

/** One row per table where the sink reports commit times, else one per connection. */
export function dataAgeRows(rows: PipelineRow[], now: number): { rows: AgeRow[]; byTable: boolean } {
  let byTable = false;
  const out: AgeRow[] = [];
  for (const r of rows) {
    const base = {
      connectionId: r.conn.connection_id,
      failed: r.health.label === "Initial load failed",
      kind: r.health.kind,
      severity: severity(r),
    };
    const tables = r.activity?.tables ?? [];
    if (tables.length) {
      byTable = true;
      for (const t of tables) {
        out.push({ ...base, key: `${base.connectionId}:${t.table}`, label: t.table, sub: r.conn.connection_name, seconds: secondsSince(t.last_commit_at, now) });
      }
    } else {
      const n = r.conn.streams?.length;
      out.push({
        ...base,
        key: base.connectionId,
        label: r.conn.connection_name,
        sub: n ? `${n} table${n === 1 ? "" : "s"}` : "connection",
        // The list's last_sync_at only stands in until live stats arrive.
        seconds: secondsSince(r.stats ? (r.stats.last_commit_at ?? r.stats.last_sync_at) : r.conn.last_sync_at, now),
      });
    }
  }
  out.sort((a, b) => a.severity - b.severity || (b.seconds ?? -1) - (a.seconds ?? -1));
  return { rows: out, byTable };
}
