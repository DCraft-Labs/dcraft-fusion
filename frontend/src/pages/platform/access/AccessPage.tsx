import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Settings2 } from "lucide-react";
import { Link, useSearchParams } from "react-router-dom";
import { loadFailed } from "@/lib/query-client";
import { formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { StaleNotice } from "@/components/ui/error-state";
import { MetricStrip } from "@/components/ui/metric-strip";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { get, useCan, useModules, usePolicies } from "../api";
import { Answer, type AnswerText } from "../components/Answer";
import { DecisionsTable } from "../components/DecisionsTable";
import { FindingsTable } from "../components/FindingsTable";
import { ModuleScreen } from "../components/ModuleScreen";
import { count } from "../labels";
import type { Policy } from "../types";
import { AccessSettingsDialog } from "./AccessSettingsDialog";
import { CheckForm } from "./CheckForm";
import { LogTable } from "./LogTable";
import { accessOptions } from "./options";
import { ScansTable } from "./ScansTable";
import { TokensPanel } from "./TokensPanel";
import { ToolsTable } from "./ToolsTable";

interface AccessSummary {
  agents: number;
  policies: number;
  tool_calls_7d: number;
  blocked_7d: number;
  would_block_7d: number;
  open_findings: number;
}

function accessAnswer(s: AccessSummary, policies: Policy[]): AnswerText {
  const enforced = policies.filter((p) => p.mode === "enforce").length;
  const findings = s.open_findings > 0 ? `${count(s.open_findings, "finding")} ${s.open_findings === 1 ? "waits" : "wait"} for you below.` : "";
  if (s.agents === 0)
    return { tone: "info", title: "No agent is registered yet", body: "Register the agents that use your tables and tools, so that rules can name them." };
  if (enforced === 0)
    return {
      tone: "warning",
      title: `Nothing here limits your ${count(s.agents, "agent")}`,
      body: `${s.policies > 0 ? `${count(s.policies, "rule")} only ${s.policies === 1 ? "watches" : "watch"}.` : "There is no access rule."} Agents see whatever their sign-in allows. ${findings}`,
    };
  return {
    tone: s.open_findings > 0 ? "warning" : "success",
    title: `${count(s.agents, "agent")}, limited by ${count(enforced, "enforced rule")}`,
    body: `${findings} Choose an agent and a table below to see exactly what it gets.`.trim(),
  };
}

const TABS = [["check", "What can they see"], ["findings", "Findings"], ["scans", "Personal data scans"], ["rules", "What rules did"], ["tools", "Tools"], ["tokens", "Tokens"], ["log", "Access log"]] as const;

const useOptions = () => accessOptions(useModules().data?.find((m) => m.module === "access")?.options);

function AccessContent() {
  const summary = useQuery({ queryKey: ["platform", "access", "summary"], queryFn: () => get<AccessSummary>("/access/summary"), refetchInterval: 60_000 });
  const policies = usePolicies("access");
  const [params, setParams] = useSearchParams();
  const tab = TABS.find(([id]) => id === params.get("tab"))?.[0] ?? "check";
  const canWrite = useCan("platform:write");
  const options = useOptions();
  const s = summary.data;
  const failed = [summary, policies].filter(loadFailed);

  return (
    <>
      <StaleNotice queries={[summary, policies]} />
      {failed.length > 0 ? (
        <Answer answer={{ tone: "error", title: "Couldn't tell what your agents can see" }} action={<Button size="sm" variant="outline" onClick={() => failed.forEach((q) => q.refetch())}>Retry</Button>} />
      ) : (
        <Answer
          answer={s && policies.data && accessAnswer(s, policies.data)}
          action={s && s.agents === 0 && <Button asChild size="sm" variant="outline"><Link to="/agents">Register an agent</Link></Button>}
        />
      )}
      {!loadFailed(summary) && (
        <MetricStrip
          aria-label="AI access in the last 7 days"
          loading={!s}
          metrics={[
            { id: "agents", label: "Agents", value: formatNumber(s?.agents), href: "/agents" },
            { id: "calls", label: "Tool calls", value: formatNumber(s?.tool_calls_7d), hint: "last 7 days" },
            { id: "blocked", label: "Blocked", value: formatNumber(s?.blocked_7d), hint: "last 7 days" },
            { id: "would", label: "Would be blocked", value: formatNumber(s?.would_block_7d), hint: "rules that only watch" },
            { id: "findings", label: "Open findings", value: formatNumber(s?.open_findings) },
          ]}
        />
      )}
      <Tabs value={tab} onValueChange={(t) => setParams(t === "check" ? {} : { tab: t }, { replace: true })}>
        <TabsList>{TABS.filter(([id]) => (id !== "log" && id !== "tools") || canWrite).map(([id, label]) => <TabsTrigger key={id} value={id}>{label}</TabsTrigger>)}</TabsList>
        <TabsContent value="check"><CheckForm /></TabsContent>
        <TabsContent value="findings"><FindingsTable module="access" /></TabsContent>
        <TabsContent value="scans"><ScansTable /></TabsContent>
        {canWrite && <TabsContent value="tools"><ToolsTable check={options.tool_changes} /></TabsContent>}
        <TabsContent value="tokens"><TokensPanel /></TabsContent>
        {canWrite && <TabsContent value="log"><LogTable keepDays={options.log_keep_days} /></TabsContent>}
        <TabsContent value="rules"><DecisionsTable module="access" /></TabsContent>
      </Tabs>
    </>
  );
}

export function AccessPage() {
  const canWrite = useCan("platform:write");
  const options = useOptions();
  const [editing, setEditing] = useState(false);
  return (
    <ModuleScreen
      module="access"
      question="What can my agents see?"
      whenOn="Checks every table, tool and language model an AI agent asks for at the gateways against your access rules. A new rule only watches until you enforce it."
      whenOff="Access rules stop at once, also the enforced ones. Agents then see everything their sign-in allows."
      actions={<Button asChild variant="outline"><Link to="/policies?module=access">Access rules</Link></Button>}
      secondaryActions={canWrite ? [{ label: "Settings", icon: <Settings2 />, onSelect: () => setEditing(true) }] : []}
    >
      <AccessContent />
      {editing && <AccessSettingsDialog options={options} onClose={() => setEditing(false)} />}
    </ModuleScreen>
  );
}
