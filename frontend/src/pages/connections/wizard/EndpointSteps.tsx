import { Link } from "react-router-dom";
import { Database, HardDrive } from "lucide-react";
import { cn } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { CONNECTOR_LABEL, connectorKind } from "@/components/ui/connector-kind";
import { EmptyState } from "@/components/ui/empty-state";
import { Section } from "@/components/ui/section";
import { Skeleton } from "@/components/ui/skeleton";
import { ReachabilityBadge } from "@/pages/connectors/components/StatusChips";
import { abilityOf, addressOf, findConnector, type Connector } from "@/pages/connect/api";
import { SystemIcon } from "@/pages/connect/SystemIcon";
import { getDestType, getSourceType } from "./model";
import type { DestinationRecord, SourceRecord } from "@/lib/records";
import { ErrorState } from "@/components/ui/error-state";

interface Props {
  /** The types of the connect service, for their names and what they can do. */
  types?: Connector[];
  loading: boolean;
  /** Set when the list could not be read, which must not look like an empty one. */
  failed?: { error: unknown; retry: () => void };
  selectedId: string;
  onSelect: (id: string) => void;
}

export function SourceStep({ sources, types, loading, failed, selectedId, onSelect }: Props & { sources: SourceRecord[] }) {
  const sourcesByType = sources.reduce((acc: Record<string, SourceRecord[]>, s) => {
    const type = getSourceType(s) ?? "other";
    if (!acc[type]) acc[type] = [];
    acc[type].push(s);
    return acc;
  }, {});

  return (
    <Section variant="panel" title="Select source" description="Choose the database or store to capture changes from.">
      {loading ? (
        <div className="space-y-2.5">
          <Skeleton className="h-16 w-full rounded-lg" />
          <Skeleton className="h-16 w-full rounded-lg" />
        </div>
      ) : failed ? (
        <ErrorState variant="plain" size="sm" title="Couldn't load your sources" error={failed.error} onRetry={failed.retry} />
      ) : Object.entries(sourcesByType).length === 0 ? (
        <EmptyState
          variant="plain"
          size="sm"
          icon={<Database />}
          title="No sources available"
          description="Add a source before creating a connection."
          action={
            <Button asChild size="sm">
              <Link to="/sources/new">Add source</Link>
            </Button>
          }
        />
      ) : (
        <div className="space-y-5">
          {Object.entries(sourcesByType).map(([type, srcs]) => (
            <div key={type} className="space-y-2">
              <h3 className="type-label">{findConnector(types, "source", type)?.name ?? CONNECTOR_LABEL[connectorKind(type)]}</h3>
              <div className="space-y-2">
                {srcs.map((s) => {
                  const selected = selectedId === s.source_id;
                  const connector = findConnector(types, "source", type);
                  const address = addressOf(s, connector) ?? [s.host, s.database_name].filter(Boolean).join(" / ");
                  return (
                    <label
                      key={s.source_id}
                      className={cn(
                        "flex cursor-pointer items-center gap-3 rounded-lg border p-3.5 transition-colors has-[:focus-visible]:ring-3 has-[:focus-visible]:ring-ring/40",
                        selected
                          ? "border-primary bg-primary/8"
                          : "border-border hover:bg-surface-1",
                      )}
                    >
                      <input
                        type="radio"
                        name="source"
                        value={s.source_id}
                        checked={selected}
                        onChange={() => onSelect(s.source_id)}
                        className="sr-only"
                      />
                      <SystemIcon type={type} category="source" size={20} />
                      <div className="min-w-0 flex-1">
                        <div className="truncate text-sm font-medium text-foreground">
                          {s.source_name}
                        </div>
                        {address && <div className="mt-0.5 truncate font-mono text-xs text-muted-foreground">{address}</div>}
                        {connector && <div className="mt-0.5 text-xs text-muted-foreground">{abilityOf(connector)}</div>}
                      </div>
                      <ReachabilityBadge status={s.connection_test_status} showTime={false} />
                    </label>
                  );
                })}
              </div>
            </div>
          ))}
        </div>
      )}
    </Section>
  );
}

export function DestinationStep({ destinations, types, loading, failed, selectedId, onSelect }: Props & { destinations: DestinationRecord[] }) {
  return (
    <Section
      variant="panel"
      title="Select destination"
      description="Choose where the copy goes."
    >
      {loading ? (
        <div className="space-y-2.5">
          <Skeleton className="h-16 w-full rounded-lg" />
          <Skeleton className="h-16 w-full rounded-lg" />
        </div>
      ) : failed ? (
        <ErrorState variant="plain" size="sm" title="Couldn't load your destinations" error={failed.error} onRetry={failed.retry} />
      ) : destinations.length === 0 ? (
        <EmptyState
          variant="plain"
          size="sm"
          icon={<HardDrive />}
          title="No destinations available"
          description="Add a destination before creating a connection."
          action={
            <Button asChild size="sm">
              <Link to="/destinations/new">Add destination</Link>
            </Button>
          }
        />
      ) : (
        <div className="space-y-2">
          {destinations.map((d) => {
            const selected = selectedId === d.destination_id;
            const dType = getDestType(d);
            const connector = findConnector(types, "destination", dType);
            const subtitle =
              addressOf(d, connector) ||
              connector?.name ||
              d.host ||
              String(d.connection_config?.warehouse || d.connection_config?.catalog_name || "") ||
              CONNECTOR_LABEL[connectorKind(dType)];
            return (
              <label
                key={d.destination_id}
                className={cn(
                  "flex cursor-pointer items-center gap-3 rounded-lg border p-3.5 transition-colors has-[:focus-visible]:ring-3 has-[:focus-visible]:ring-ring/40",
                  selected
                    ? "border-primary bg-primary/8"
                    : "border-border hover:bg-surface-1",
                )}
              >
                <input
                  type="radio"
                  name="dest"
                  value={d.destination_id}
                  checked={selected}
                  onChange={() => onSelect(d.destination_id)}
                  className="sr-only"
                />
                <SystemIcon type={dType} category="destination" size={20} />
                <div className="min-w-0 flex-1">
                  <div className="truncate text-sm font-medium text-foreground">
                    {d.destination_name}
                  </div>
                  <div className="mt-0.5 truncate font-mono text-xs text-muted-foreground">
                    {subtitle}
                    {d.database_name ? ` / ${d.database_name}` : ""}
                  </div>
                  {connector && <div className="mt-0.5 text-xs text-muted-foreground">{abilityOf(connector)}</div>}
                </div>
                <ReachabilityBadge status={d.connection_test_status} showTime={false} />
              </label>
            );
          })}
        </div>
      )}
    </Section>
  );
}
