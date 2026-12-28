import { useState, type ReactNode } from "react";
import { Link } from "react-router-dom";
import { GitBranch, Shuffle } from "lucide-react";
import { Panel, TABLE, TD, TH } from "@/components/charts/panel";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { CodeBlock } from "@/components/ui/code-block";
import { EmptyState } from "@/components/ui/empty-state";
import { ErrorState } from "@/components/ui/error-state";
import { RelativeTime } from "@/components/ui/relative-time";
import { SkeletonText } from "@/components/ui/skeleton";
import { StatusBadge } from "@/components/ui/status-badge";
import { humanizeStatus, statusKind } from "@/lib/status";
import { formatNumber } from "@/lib/utils";
import type { SavedStep } from "../components/transform-steps";
import { Drawer } from "./Drawer";

interface SchemaChanges {
  total?: number;
  schema_changes?: {
    change_id?: string;
    id?: string;
    table_name?: string | null;
    stream_name?: string | null;
    status: string;
    change_type?: string | null;
    detected_at: string;
  }[];
}

export interface TransformRow {
  key: string;
  streamName: string;
  column: string;
  type: string;
  outputColumn: string;
  detail: string;
  raw: SavedStep;
}

interface QueryLike {
  data: unknown;
  error: unknown;
  refetch: () => unknown;
  isFetching: boolean;
}

export function TransformsTab({ connectionId, rows, query, failed, preview }: { connectionId: string; rows: TransformRow[]; query: QueryLike; failed: boolean; preview?: ReactNode }) {
  const [spec, setSpec] = useState(false);
  return (
    <Panel
      title="Transforms"
      count={rows.length ? <span className="@max-[420px]:hidden">{rows.length}</span> : undefined}
      className="flex-1"
      actions={
        rows.length > 0 ? (
          <>
            {preview}
            <Button size="sm" variant="ghost" onClick={() => setSpec(true)}>
              Specification
            </Button>
            <Button size="sm" variant="outline" asChild>
              <Link to={`/connections/${connectionId}/edit`}>
                Edit<span className="@max-[420px]:sr-only"> transforms</span>
              </Link>
            </Button>
          </>
        ) : (
          <Button size="sm" variant="outline" asChild>
            <Link to={`/connections/${connectionId}/edit`}>Edit</Link>
          </Button>
        )
      }
    >
      {failed ? (
        <ErrorState variant="plain" size="sm" title="Couldn't load the transforms" error={query.error} onRetry={() => query.refetch()} retrying={query.isFetching} />
      ) : query.data === undefined ? (
        <SkeletonText lines={4} className="p-4" />
      ) : rows.length === 0 ? (
        <EmptyState
          variant="plain"
          size="sm"
          icon={<Shuffle />}
          title="No transforms configured"
          description="Add per-column transforms in Edit connection."
          action={
            <Button size="sm" variant="outline" asChild>
              <Link to={`/connections/${connectionId}/edit`}>Set up transforms</Link>
            </Button>
          }
        />
      ) : (
        <table className={TABLE}>
          <caption className="sr-only">Stream transforms</caption>
          <thead>
            <tr>
              <th className={TH}>Stream</th>
              <th className={`${TH} w-32`}>Type</th>
              <th className={`${TH} @max-[480px]:hidden`}>Column</th>
              <th className={`${TH} @max-[640px]:hidden`}>Output</th>
              <th className={`${TH} @max-[640px]:hidden`}>Configuration</th>
            </tr>
          </thead>
          <tbody>
            {rows.map((r) => (
              <tr key={r.key}>
                <td className={`${TD} truncate whitespace-nowrap font-mono text-xs`} title={r.streamName}>
                  {r.streamName}
                  <span className="hidden @max-[480px]:block">{r.column}</span>
                </td>
                <td className={TD}>
                  <Badge variant="secondary">{r.type}</Badge>
                </td>
                <td className={`${TD} truncate whitespace-nowrap font-mono text-xs @max-[480px]:hidden`} title={r.column}>
                  {r.column}
                </td>
                <td className={`${TD} truncate whitespace-nowrap font-mono text-xs @max-[640px]:hidden`} title={r.outputColumn}>
                  {r.outputColumn}
                </td>
                <td className={`${TD} truncate whitespace-nowrap font-mono text-xs @max-[640px]:hidden`} title={r.detail}>
                  {r.detail}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      <Drawer open={spec} onClose={() => setSpec(false)} title="Transform specification">
        <CodeBlock title="transform_overrides" code={rows.map((t) => ({ stream: t.streamName, ...t.raw }))} language="json" />
      </Drawer>
    </Panel>
  );
}

export function SchemaTab({ connectionId, data, query, failed }: { connectionId: string; data: SchemaChanges | undefined; query: QueryLike; failed: boolean }) {
  const changes = data?.schema_changes ?? [];
  const total = data ? formatNumber(data.total ?? changes.length) : failed ? "Unavailable" : "…";
  return (
    <Panel
      title="Schema evolution"
      className="flex-1"
      actions={
        <Button size="sm" variant="outline" asChild>
          <Link to={`/schema-evolution/${connectionId}`}>View full history</Link>
        </Button>
      }
      footer={
        <span className="min-w-0 truncate">
          Detected changes: <span className="num text-foreground">{total}</span>
        </span>
      }
    >
      {failed ? (
        <ErrorState variant="plain" size="sm" title="Couldn't load schema changes" error={query.error} onRetry={() => query.refetch()} retrying={query.isFetching} />
      ) : data === undefined ? (
        <SkeletonText lines={3} className="p-4" />
      ) : changes.length === 0 ? (
        <EmptyState variant="plain" size="sm" icon={<GitBranch />} title="No schema changes detected" description="Column additions, type changes, and drops on source tables appear here." />
      ) : (
        <table className={TABLE}>
          <caption className="sr-only">Recent schema changes</caption>
          <thead>
            <tr>
              <th className={TH}>Table</th>
              <th className={`${TH} w-32`}>Status</th>
              <th className={`${TH} @max-[480px]:hidden`}>Change</th>
              <th className={`${TH} w-28 @max-[640px]:hidden`}>Detected</th>
            </tr>
          </thead>
          <tbody>
            {changes.map((e, i) => (
              <tr key={e.change_id ?? e.id ?? String(i)}>
                <td className={`${TD} truncate whitespace-nowrap font-mono text-xs`}>{e.table_name ?? e.stream_name ?? "—"}</td>
                <td className={TD}>
                  <StatusBadge kind={statusKind(e.status)} label={humanizeStatus(e.status)} size="sm" />
                </td>
                <td className={`${TD} @max-[480px]:hidden`}>{e.change_type ? humanizeStatus(e.change_type) : "—"}</td>
                <td className={`${TD} @max-[640px]:hidden`}>
                  <RelativeTime date={e.detected_at} />
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </Panel>
  );
}
