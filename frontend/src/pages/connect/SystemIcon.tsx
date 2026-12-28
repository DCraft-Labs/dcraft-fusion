import { AppWindow, Database, Files, Radio, Warehouse, Waypoints, type LucideIcon } from "lucide-react";
import { ConnectorIcon } from "@/components/ui/connector-icon";
import { connectorKind } from "@/components/ui/connector-kind";
import { useConnector, type Category, type SystemGroup } from "./api";

const MARK: Record<SystemGroup, LucideIcon> = {
  databases: Database,
  streams: Radio,
  files: Files,
  apps: AppWindow,
  warehouses: Warehouse,
  vectors: Waypoints,
};

/** The mark of a type, or that of its group for a type this console has no logo for. */
export function SystemIcon({ type, category, size = 16, framed = true }: { type?: string | null; category: Category; size?: number; framed?: boolean }) {
  const connector = useConnector(category, type);
  const kind = connectorKind(type);
  // The bucket logo is also the fallback of the other clouds' storage, which have a mark here.
  if (!connector || (kind === "s3" ? type?.includes("s3") : kind !== "generic")) return <ConnectorIcon type={type} framed={framed} size={size} />;
  const Mark = MARK[connector.group] ?? Database;
  if (!framed) return <Mark size={size} strokeWidth={1.75} className="shrink-0 text-muted-foreground" aria-hidden="true" />;
  const box = Math.round(size * 1.75);
  return (
    <span
      aria-hidden="true"
      className="inline-flex shrink-0 items-center justify-center rounded-lg border border-border bg-surface-3 text-muted-foreground"
      style={{ width: box, height: box, borderRadius: box >= 40 ? 10 : 7 }}
    >
      <Mark size={size} strokeWidth={1.75} />
    </span>
  );
}
