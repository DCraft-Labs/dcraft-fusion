import { Link, useSearchParams } from "react-router-dom";
import { ListChecks, Plus } from "lucide-react";
import { loadFailed } from "@/lib/query-client";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { RelativeTime } from "@/components/ui/relative-time";
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { useCan, useModules, usePolicies } from "../api";
import { ModeBadge } from "../components/badges";
import { MODULE_LABEL, POLICY_MODULES, count } from "../labels";
import type { Policy } from "../types";
import { ruleSentences } from "./describe";

const columns: DataTableColumn<Policy>[] = [
  {
    id: "name",
    header: "Rule",
    mobile: "primary",
    sortable: true,
    sortValue: (p) => p.name,
    cell: (p) => (
      <div className="space-y-0.5">
        <span className="block font-medium">{p.name}</span>
        <span className="line-clamp-2 whitespace-normal text-xs text-muted-foreground">{ruleSentences(p).join(" ")}</span>
      </div>
    ),
  },
  { id: "mode", header: "Mode", width: "150px", mobile: "status", sortable: true, sortValue: (p) => p.mode, cell: (p) => <ModeBadge mode={p.mode} /> },
  { id: "module", header: "Module", width: "110px", sortable: true, sortValue: (p) => p.module, cell: (p) => MODULE_LABEL[p.module] },
  { id: "changed", header: "Changed", width: "110px", sortable: true, sortValue: (p) => p.updated_at, cell: (p) => <RelativeTime date={p.updated_at} className="text-muted-foreground" /> },
];

export function PoliciesPage() {
  const canWrite = useCan("platform:write");
  const query = usePolicies();
  const modules = useModules();
  const [params, setParams] = useSearchParams();
  const module = POLICY_MODULES.find((m) => m === params.get("module"));
  const shown = query.data?.filter((p) => !module || p.module === module);
  const off = POLICY_MODULES.filter((m) => modules.data?.find((x) => x.module === m)?.enabled === false && shown?.some((p) => p.module === m && p.mode !== "off"));
  const add = canWrite && (
    <Button asChild><Link to={module ? `/policies/new?module=${module}` : "/policies/new"}><Plus />Add a rule</Link></Button>
  );
  const enforced = shown?.filter((p) => p.mode === "enforce").length ?? 0;

  return (
    <Page>
      <PageHeader
        title="Policies"
        description="Rules for cost, AI access and residency. A rule that watches only records what it would do."
        meta={shown && shown.length > 0 ? `${count(enforced, "rule")} enforced of ${shown.length}` : undefined}
        actions={add}
      />
      <StaleNotice queries={[query, modules]} />
      {off.length > 0 && (
        <InlineAlert tone="warning" title={`${off.map((m) => MODULE_LABEL[m]).join(" and ")} ${off.length === 1 ? "is" : "are"} switched off`}>
          Rules of a module that is off are not applied, also when they say enforced.
        </InlineAlert>
      )}
      <Tabs value={module ?? "all"} onValueChange={(v) => setParams(v === "all" ? {} : { module: v }, { replace: true })}>
        <TabsList>
          <TabsTrigger value="all">All</TabsTrigger>
          {POLICY_MODULES.map((m) => <TabsTrigger key={m} value={m}>{MODULE_LABEL[m]}</TabsTrigger>)}
        </TabsList>
      </Tabs>
      <DataTable
        caption="Rules"
        data={shown}
        columns={columns}
        rowKey={(p) => p.policy_id}
        rowHref={(p) => `/policies/${p.policy_id}`}
        defaultSort={{ id: "name" }}
        loading={query.isLoading}
        error={loadFailed(query) ? query.error ?? true : undefined}
        onRetry={() => query.refetch()}
        empty={
          <EmptyState
            variant="plain"
            icon={<ListChecks />}
            title={module ? `No rules for ${MODULE_LABEL[module]} yet` : "No rules yet"}
            description="A new rule only watches. Look at what it would do for some days, then enforce it."
            action={add}
          />
        }
      />
    </Page>
  );
}
