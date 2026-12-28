import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { MapPin, Route, Server } from "lucide-react";
import { Link, useSearchParams } from "react-router-dom";
import { loadFailed } from "@/lib/query-client";
import { formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { StatusBadge } from "@/components/ui/status-badge";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { get, useCan, usePolicies } from "../api";
import { Answer, type AnswerText } from "../components/Answer";
import { FindingsTable } from "../components/FindingsTable";
import { ModuleScreen } from "../components/ModuleScreen";
import { TableRuleDialog } from "../components/TableRuleDialog";
import { count, sentence } from "../labels";
import { EnginesDialog, type EngineRegion } from "./EnginesDialog";
import { AssessmentsTable } from "./AssessmentsTable";
import { KeysTable } from "./KeysTable";
import { PlacesTable } from "./PlacesTable";
import { RoutingDialog } from "./RoutingDialog";
import { RulePacks } from "./RulePacks";
import { TransfersTable } from "./TransfersTable";

interface Verdict {
  allowed: boolean;
  enforced: boolean;
  reason: string;
}
interface MapRow {
  table_ref: string;
  /** Typed for this table. */
  region: string | null;
  /** Of its destination, or else what a person typed for the table. Two when what was typed and found differ. */
  regions: string[];
  personal_columns: number;
  /** Null: the table was never measured, so nobody knows how many. */
  unchecked_columns: number | null;
  engines: (EngineRegion & Verdict)[];
  /** Whether the table may be stored where it is. Null without a region. */
  stored: Verdict | null;
}

const useMap = () => useQuery({ queryKey: ["platform", "residency", "map"], queryFn: () => get<MapRow[]>("/residency/map") });
const useEngines = () => useQuery({ queryKey: ["platform", "residency", "engines"], queryFn: () => get<EngineRegion[]>("/residency/engines") });

function mapAnswer(rows: MapRow[]): AnswerText {
  if (rows.length === 0) return { tone: "neutral", title: "There are no lake tables yet" };
  const personal = rows.filter((r) => r.personal_columns > 0);
  const unsure = rows.filter((r) => r.unchecked_columns !== 0).length;
  const rest = unsure > 0 ? `${count(unsure, "table")} ${unsure === 1 ? "has" : "have"} columns nobody checked, so there may be more.` : "";
  if (personal.length === 0)
    return unsure > 0
      ? { tone: "info", title: "Not known yet. No column is tagged as personal", body: `${rest} Check them under Column tags.` }
      : { tone: "success", title: "Nowhere. Every column was checked and none is personal" };
  const byRegion = new Map<string, number>();
  for (const r of personal) byRegion.set(r.regions.join(" or "), (byRegion.get(r.regions.join(" or ")) ?? 0) + 1);
  const places = [...byRegion].sort((a, b) => b[1] - a[1]).map(([region, n]) => (region ? `${region} (${count(n, "table")})` : `an unknown region (${count(n, "table")})`));
  const wrong = rows.filter((r) => r.stored && !r.stored.allowed).length;
  return {
    tone: wrong > 0 ? "error" : byRegion.has("") || unsure > 0 ? "warning" : "success",
    title: `In ${places.join(", ")}`,
    body: [wrong > 0 && `${count(wrong, "table")} ${wrong === 1 ? "is" : "are"} stored outside the allowed regions.`, rest].filter(Boolean).join(" ") || undefined,
  };
}

/** A rule that only watches lets the query through, which must be plain to see. */
function EngineList({ row }: { row: MapRow }) {
  if (row.engines.length === 0) return <span className="text-faint">No engine is listed</span>;
  return (
    <ul className="flex flex-wrap gap-x-3 gap-y-1">
      {row.engines.map((e) => (
        <li key={e.engine} title={e.reason ? sentence(e.reason) : undefined}>
          <StatusBadge
            size="sm"
            variant="plain"
            kind={e.allowed ? "healthy" : e.enforced ? "paused" : "failed"}
            label={`${e.engine}: ${e.allowed ? "allowed" : e.enforced ? "blocked" : "not allowed, still let through"}`}
          />
        </li>
      ))}
    </ul>
  );
}

const columns: DataTableColumn<MapRow>[] = [
  { id: "table", header: "Table", mobile: "primary", sortable: true, sortValue: (r) => r.table_ref, cell: (r) => <Link to={`/column-tags/${encodeURIComponent(r.table_ref)}`} className="break-all font-mono text-xs font-medium hover:underline">{r.table_ref}</Link> },
  {
    id: "region",
    header: "Stored in",
    width: "170px",
    mobile: "status",
    sortable: true,
    sortValue: (r) => r.regions.join(" or "),
    cell: (r) =>
      r.regions.length === 0 ? <StatusBadge kind="lagging" label="Not known" size="sm" variant="plain" /> :
      r.stored && !r.stored.allowed ? <StatusBadge kind="failed" label={`${r.regions.join(" or ")}: not allowed`} size="sm" /> :
      r.regions.join(" or "),
  },
  { id: "personal", header: "Personal columns", numeric: true, width: "140px", sortable: true, sortValue: (r) => r.personal_columns, cell: (r) => formatNumber(r.personal_columns) },
  { id: "unchecked", header: "Not checked", numeric: true, width: "120px", sortable: true, sortValue: (r) => r.unchecked_columns ?? Infinity, cell: (r) => (r.unchecked_columns === null ? <span className="text-muted-foreground">Not known</span> : formatNumber(r.unchecked_columns)) },
  { id: "engines", header: "Who may read it", cell: (r) => <EngineList row={r} /> },
];

const TABS = [["map", "Map"], ["places", "Places"], ["keys", "Encryption keys"], ["transfers", "Transfers"], ["assessments", "Assessments"], ["packs", "Rules for privacy laws"], ["findings", "Findings"]] as const;

function ResidencyContent() {
  const canWrite = useCan("platform:write");
  const map = useMap();
  const engines = useEngines();
  const policies = usePolicies("residency");
  const [params, setParams] = useSearchParams();
  const tab = TABS.find(([id]) => id === params.get("tab"))?.[0] ?? "map";
  const [region, setRegion] = useState<string | null>(null);
  const [editing, setEditing] = useState(false);
  const [routing, setRouting] = useState(false);
  const active = policies.data?.filter((p) => p.mode !== "off").length;

  return (
    <>
      <StaleNotice queries={[map, engines, policies]} />
      {loadFailed(map) ? (
        <Answer answer={{ tone: "error", title: "Couldn't tell where personal data lives" }} action={<Button size="sm" variant="outline" onClick={() => map.refetch()}>Retry</Button>} />
      ) : (
        <Answer answer={map.data && mapAnswer(map.data)} />
      )}
      {active === 0 && (
        <p className="text-ui text-muted-foreground">
          No residency rule is on, so every engine counts as allowed. <Link to="/policies/new?module=residency" className="text-accent-text hover:underline">Add a rule</Link> or <Link to="/residency?tab=packs" className="text-accent-text hover:underline">start from one for a privacy law</Link>.
        </p>
      )}
      <Tabs value={tab} onValueChange={(t) => setParams(t === "map" ? {} : { tab: t }, { replace: true })}>
        <TabsList>{TABS.map(([id, label]) => <TabsTrigger key={id} value={id}>{label}</TabsTrigger>)}</TabsList>
        <TabsContent value="map" className="space-y-3">
          {canWrite && (
            <div className="flex flex-wrap justify-end gap-2">
              <Button size="sm" variant="outline" disabled={!engines.data} onClick={() => setRouting(true)}><Route />Routing by region</Button>
              <Button size="sm" variant="outline" disabled={!engines.data} onClick={() => setEditing(true)}><Server />Where engines run</Button>
            </div>
          )}
          <DataTable
            caption="Where each table is stored and which engines may read it"
            data={map.data}
            columns={columns}
            rowKey={(r) => r.table_ref}
            defaultSort={{ id: "personal", desc: true }}
            mobileFacts={4}
            loading={map.isLoading}
            error={loadFailed(map) ? map.error ?? true : undefined}
            onRetry={() => map.refetch()}
            rowActions={canWrite ? (r) => (r.region || r.regions.length === 0) && <Button size="xs" variant="outline" aria-label={`Set the region of ${r.table_ref}`} onClick={() => setRegion(r.table_ref)}>{r.region ? "Change region" : "Set region"}</Button> : undefined}
            empty={<EmptyState variant="plain" icon={<MapPin />} title="No lake tables yet" description="Tables appear here once a connection copies them into an Iceberg destination." />}
          />
        </TabsContent>
        <TabsContent value="places"><PlacesTable /></TabsContent>
        <TabsContent value="keys"><KeysTable /></TabsContent>
        <TabsContent value="transfers"><TransfersTable /></TabsContent>
        <TabsContent value="assessments"><AssessmentsTable /></TabsContent>
        <TabsContent value="packs"><RulePacks /></TabsContent>
        <TabsContent value="findings"><FindingsTable module="residency" /></TabsContent>
      </Tabs>
      {region && <TableRuleDialog tableRef={region} field="region" onClose={() => setRegion(null)} />}
      {routing && engines.data && <RoutingDialog engines={engines.data} onClose={() => setRouting(false)} />}
      {editing && engines.data && <EnginesDialog engines={engines.data} onClose={() => setEditing(false)} />}
    </>
  );
}

export function ResidencyPage() {
  return (
    <ModuleScreen
      module="residency"
      question="Where does personal data live?"
      whenOn="Shows where tables with personal data are stored and which engines may read them, and checks queries and new copies against your residency rules. A new rule only watches until you enforce it."
      whenOff="Residency rules stop at once, also the enforced ones. Personal data can then be read from any region."
      actions={<Button asChild variant="outline"><Link to="/policies?module=residency">Residency rules</Link></Button>}
    >
      <ResidencyContent />
    </ModuleScreen>
  );
}
