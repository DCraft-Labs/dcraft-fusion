import { Link } from "react-router-dom";
import { Button } from "@/components/ui/button";
import { CodeBlock } from "@/components/ui/code-block";
import { KeyValue, type KeyValueItem } from "@/components/ui/key-value";
import { RelativeTime } from "@/components/ui/relative-time";
import { formatNumber } from "@/lib/utils";
import { Drawer } from "./Drawer";
import type { LiveStats } from "./live-data";
import type { Issue } from "./PipelinePosition";
import type { ConnectionRecord } from "@/lib/records";
import type { FirstLoad } from "./CommitsTab";

interface DrawerProps {
  open: boolean;
  onClose: () => void;
  connectionId: string;
}

export function IssuesDrawer({
  open,
  onClose,
  connectionId,
  name,
  issues,
  loadTables,
  loadFailed,
}: DrawerProps & { name: string; issues: Issue[]; loadTables: FirstLoad["tables"]; loadFailed: boolean }) {
  const errored = loadTables.filter((t) => t.error);
  return (
    <Drawer open={open} onClose={onClose} title={`${name} · details`}>
      {issues.length === 0 && <p className="text-ui text-muted-foreground">Nothing needs attention now.</p>}
      {issues.map((issue) => (
        <div
          key={issue.id}
          className="space-y-2 rounded-lg border p-3 text-ui"
          style={{ borderColor: `var(--status-${issue.tone}-line)`, background: `var(--status-${issue.tone}-soft)` }}
        >
          <p className="font-semibold" style={{ color: `var(--status-${issue.tone})` }}>
            {issue.title}
          </p>
          <p className="whitespace-pre-wrap [overflow-wrap:anywhere]">{issue.text}</p>
          {issue.action && (
            <Button size="sm" variant="outline" loading={issue.action.loading} onClick={issue.action.onClick}>
              {issue.action.label}
            </Button>
          )}
        </div>
      ))}
      {errored.length > 0 && (
        <ul className="space-y-2 text-ui">
          {errored.map((t, i) => (
            <li key={`${t.table_name}-${i}`} className="[overflow-wrap:anywhere]">
              <span className="font-mono text-xs">{t.table_name}</span>: {t.error}
            </li>
          ))}
        </ul>
      )}
      {loadFailed && (
        <div className="flex flex-wrap gap-2">
          <Button size="sm" variant="outline" asChild>
            <Link to={`/connections/${connectionId}/edit`}>Edit connection</Link>
          </Button>
          <Button size="sm" variant="ghost" asChild>
            <Link to="/dlq">Dead letter queue</Link>
          </Button>
        </div>
      )}
    </Drawer>
  );
}

export function DetailsDrawer({
  open,
  onClose,
  connectionId,
  connection,
  stats,
  statsFailed,
  streamsLabel,
  snapshotNote,
}: DrawerProps & {
  connection: ConnectionRecord;
  stats: LiveStats | undefined;
  statsFailed: boolean;
  streamsLabel: string;
  snapshotNote?: string;
}) {
  const rowsSynced = stats?.total_rows_synced ?? 0;
  const detailsItems: KeyValueItem[] = [
    { label: "Connection ID", value: connection.connection_id, mono: true, copy: connection.connection_id },
    {
      label: "Source",
      value: connection.source?.source_name ? (
        <Link to={`/sources/${connection.source_id}`} className="text-foreground underline-offset-4 hover:underline">
          {connection.source.source_name}
        </Link>
      ) : (
        connection.source_id
      ),
    },
    {
      label: "Destination",
      value: connection.destination?.destination_name ? (
        <Link to={`/destinations/${connection.destination_id}`} className="text-foreground underline-offset-4 hover:underline">
          {connection.destination.destination_name}
        </Link>
      ) : (
        connection.destination_id
      ),
    },
    { label: "Streams", value: streamsLabel },
    { label: "Created", value: connection.created_at ? <RelativeTime date={connection.created_at} /> : null },
    {
      label: "Last sync",
      value: stats?.last_sync_at ? <RelativeTime date={stats.last_sync_at} /> : statsFailed ? "Unavailable" : "not reported",
    },
    { label: "Changes applied", value: rowsSynced > 0 ? formatNumber(rowsSynced) : statsFailed ? "Unavailable" : "not reported" },
    { label: "Writer commits", value: stats?.commits != null ? formatNumber(stats.commits) : "not reported" },
    { label: "Writer errors", value: stats?.sink_errors != null ? formatNumber(stats.sink_errors) : "not reported" },
  ];
  const limits = connection.resource_limits;

  return (
    <Drawer open={open} onClose={onClose} title="Connection details">
      <KeyValue layout="rows" items={detailsItems} />
      {snapshotNote && <p className="text-ui text-muted-foreground">{snapshotNote}.</p>}
      {limits && Object.keys(limits).length > 0 && (
        <div className="space-y-2">
          <h3 className="text-ui font-semibold">Resource limits</h3>
          <CodeBlock title="resource_limits" code={limits} language="json" />
        </div>
      )}
      <Button size="sm" variant="outline" asChild>
        <Link to={`/connections/${connectionId}/edit`}>Edit</Link>
      </Button>
    </Drawer>
  );
}
