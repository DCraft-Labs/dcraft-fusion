import { useState } from "react";
import { Coins, Download, ListChecks } from "lucide-react";
import { Link, useSearchParams } from "react-router-dom";
import { loadFailed } from "@/lib/query-client";
import { formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { StaleNotice } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { MetricStrip } from "@/components/ui/metric-strip";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { useCan } from "../api";
import { Answer, type AnswerText } from "../components/Answer";
import { DecisionsTable } from "../components/DecisionsTable";
import { ModuleScreen } from "../components/ModuleScreen";
import { count, formatUsd } from "../labels";
import { EnginesTable } from "./EnginesTable";
import { EstimateForm } from "./EstimateForm";
import { ExportDialog } from "./ExportDialog";
import { GuardPanel } from "./GuardPanel";
import { IdleTable } from "./IdleTable";
import { ImportsPanel } from "./ImportsPanel";
import { PricesDialog } from "./PricesDialog";
import { RefusalsTable } from "./RefusalsTable";
import { TeamsPanel } from "./TeamsPanel";
import { ShortcutsPanel } from "./ShortcutsPanel";
import { TokensPanel } from "./TokensPanel";
import { TransfersPanel } from "./TransfersPanel";
import { WasteTable } from "./WasteTable";
import { useCostSummary, useWaste, type CostSummary, type WasteRow } from "./api";
import { useIdle, type IdleRow } from "./watch";

function wasteAnswer(s: CostSummary, waste: WasteRow[], idle: IdleRow[], days: number): AnswerText {
  const idleUsd = idle.reduce((n, r) => n + (r.idle_usd ?? 0), 0);
  const idleText = `Warehouses that ran without a query cost ${formatUsd(idleUsd)}. See Idle warehouses.`;
  if (s.queries === 0)
    return { tone: "info", title: "Not known yet. No query history was imported", body: "Add a warehouse login under Imports and read its history. The amounts here come from real queries only." };
  if (waste.length === 0 && idleUsd > 0) return { tone: "warning", title: `In idle warehouses. They cost ${formatUsd(idleUsd)} in ${days} days`, body: "The queries themselves showed no waste. See Idle warehouses for what to change." };
  if (waste.length === 0) return { tone: "success", title: `Nowhere we can see. ${count(s.queries, "query", "queries")} in the last ${days} days showed no waste` };
  const saving = waste.reduce((n, w) => n + w.saving_usd, 0);
  if (saving === 0)
    return { tone: "warning", title: `In ${count(waste.length, "place")}, but the amount is not known`, body: "Set your prices to see money, or import more history so that queries can be compared." + (idleUsd > 0 ? ` ${idleText}` : "") };
  const top = waste.reduce((a, b) => (b.saving_usd > a.saving_usd ? b : a));
  return {
    tone: "warning",
    title: `In ${count(waste.length, "place")}. About ${formatUsd(saving)} could have been saved in ${days} days`,
    body: `The largest is ${formatUsd(top.saving_usd)}, ${top.engine === "storage" ? `for storing ${top.sql_shape}, which nobody reads` : `from one query that ran ${count(top.runs, "time")}`}.${idleUsd > 0 ? ` ${idleText}` : ""}`,
  };
}

/** One value per day in UTC, as the server counts them; 0 for days without a query. */
function perDay(s: CostSummary, days: number, key: "spend_usd" | "waste_usd"): number[] {
  const byDay = new Map(s.by_day.map((d) => [d.day, d[key]]));
  return Array.from({ length: days }, (_, i) => byDay.get(new Date(Date.now() - (days - 1 - i) * 86_400_000).toISOString().slice(0, 10)) ?? 0);
}

const TABS = [["waste", "Waste"], ["idle", "Idle warehouses"], ["running", "Running queries"], ["shortcuts", "Reuse and move"], ["models", "AI models"], ["transfers", "Data transfer"], ["teams", "Teams"], ["rules", "What rules did"], ["estimate", "Estimate a query"], ["imports", "Imports"]] as const;

function CostContent({ days }: { days: number }) {
  const summary = useCostSummary(days);
  const waste = useWaste(days);
  const idle = useIdle(days);
  const [params, setParams] = useSearchParams();
  const tab = TABS.find(([id]) => id === params.get("tab"))?.[0] ?? "waste";
  const s = summary.data;
  const failed = [summary, waste, idle].filter(loadFailed);
  const noPrice = !!s && s.queries > 0 && s.spend_usd === 0;

  return (
    <>
      <StaleNotice queries={[summary, waste, idle]} />
      {failed.length > 0 ? (
        <Answer answer={{ tone: "error", title: "Couldn't work out what queries cost" }} action={<Button size="sm" variant="outline" onClick={() => failed.forEach((q) => q.refetch())}>Retry</Button>} />
      ) : (
        <Answer answer={s && waste.data && idle.data && wasteAnswer(s, waste.data, idle.data, days)} />
      )}
      {!loadFailed(summary) && (
        <MetricStrip
          aria-label="Cost"
          loading={!s}
          metrics={[
            { id: "spend", label: "Spent", value: noPrice ? "Not known" : formatUsd(s?.spend_usd), hint: noPrice ? "no price is set" : "imported history", sparkline: s && !noPrice ? perDay(s, days, "spend_usd") : undefined },
            { id: "waste", label: "Wasted", value: noPrice ? "Not known" : formatUsd(s?.waste_usd), hint: "in queries", sparkline: s && !noPrice ? perDay(s, days, "waste_usd") : undefined, sparklineColor: 3 },
            { id: "queries", label: "Queries", value: formatNumber(s?.queries), hint: "imported" },
            { id: "blocked", label: "Blocked by rules", value: formatNumber(s?.blocked), hint: s && s.blocked_estimated_usd > 0 ? `about ${formatUsd(s.blocked_estimated_usd)} not spent` : undefined },
            { id: "stopped", label: "Stopped while running", value: formatNumber(s?.stopped) },
            { id: "would", label: "Would be blocked", value: formatNumber(s?.would_block), hint: "rules that only watch" },
          ]}
        />
      )}
      {s && s.gateway.queries > 0 && (
        <InlineAlert tone={s.gateway.not_estimated > 0 ? "warning" : "neutral"}>
          {count(s.gateway.queries, "query", "queries")} went through the SQL gateway, with an estimated cost of {formatUsd(s.gateway.estimated_usd)}.
          {s.gateway.not_estimated > 0 && ` ${formatNumber(s.gateway.not_estimated)} of them could not be estimated and are not in that amount.`}
        </InlineAlert>
      )}
      <Tabs value={tab} onValueChange={(t) => setParams(t === "waste" ? {} : { tab: t }, { replace: true })}>
        <TabsList>{TABS.map(([id, label]) => <TabsTrigger key={id} value={id}>{label}</TabsTrigger>)}</TabsList>
        <TabsContent value="waste"><div className="space-y-6"><WasteTable days={days} /><EnginesTable days={days} /></div></TabsContent>
        <TabsContent value="idle"><IdleTable days={days} /></TabsContent>
        <TabsContent value="running"><GuardPanel days={days} /></TabsContent>
        <TabsContent value="shortcuts"><ShortcutsPanel days={days} /></TabsContent>
        <TabsContent value="models"><TokensPanel days={days} /></TabsContent>
        <TabsContent value="transfers"><TransfersPanel days={days} /></TabsContent>
        <TabsContent value="teams"><TeamsPanel /></TabsContent>
        <TabsContent value="rules"><div className="space-y-6"><DecisionsTable module="cost" /><RefusalsTable /></div></TabsContent>
        <TabsContent value="estimate"><EstimateForm /></TabsContent>
        <TabsContent value="imports"><ImportsPanel days={days} /></TabsContent>
      </Tabs>
    </>
  );
}

export function CostPage() {
  const canWrite = useCan("platform:write");
  const [days, setDays] = useState(30);
  const [prices, setPrices] = useState(false);
  const [exporting, setExporting] = useState(false);
  return (
    <ModuleScreen
      module="cost"
      question="Where is money wasted?"
      whenOn="Reads the history of your warehouses to find waste, and checks queries at the SQL gateway against your cost rules. A new rule only watches until you enforce it."
      whenOff="Cost rules stop at once, also the enforced ones. No history is imported, no running query is watched or stopped, and teams raise no alerts."
      actions={
        <Select value={String(days)} onValueChange={(v) => setDays(Number(v))}>
          <SelectTrigger aria-label="Period" className="w-36"><SelectValue /></SelectTrigger>
          <SelectContent>{[7, 30, 90, 365].map((d) => <SelectItem key={d} value={String(d)}>Last {d} days</SelectItem>)}</SelectContent>
        </Select>
      }
      secondaryActions={[
        ...(canWrite ? [{ label: "Prices", icon: <Coins />, onSelect: () => setPrices(true) }] : []),
        { label: "Export (FOCUS)", icon: <Download />, onSelect: () => setExporting(true) },
      ]}
    >
      <CostContent days={days} />
      <p className="text-ui text-muted-foreground">
        <Link to="/policies?module=cost" className="inline-flex items-center gap-1.5 text-accent-text hover:underline"><ListChecks className="size-4" />See the cost rules</Link>
      </p>
      {exporting && <ExportDialog onClose={() => setExporting(false)} />}
      {prices && <PricesDialog onClose={() => setPrices(false)} />}
    </ModuleScreen>
  );
}
