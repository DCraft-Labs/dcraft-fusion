import { useParams } from "react-router-dom";
import { useQuery } from "@tanstack/react-query";
import { ExternalLink, Plug } from "lucide-react";
import { api } from "@/lib/api";
import { loadFailed } from "@/lib/query-client";
import { DetailLoadError } from "@/components/ui/error-state";
import { Badge } from "@/components/ui/badge";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Section } from "@/components/ui/section";
import { KeyValue } from "@/components/ui/key-value";
import { CodeBlock } from "@/components/ui/code-block";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { Tabs, TabsList, TabsTrigger, TabsContent } from "@/components/ui/tabs";
import { EmptyState } from "@/components/ui/empty-state";
import { SystemIcon } from "@/pages/connect/SystemIcon";
import { CopyableId } from "@/components/ui/copyable-id";
import { Skeleton } from "@/components/ui/skeleton";
import { ResourceStatusBadge } from "./components/StatusChips";

interface UsageItem {
  id: string;
  name: string;
  type: "source" | "destination";
  status?: string;
}

export function ConnectorDetailPage() {
  const { id } = useParams<{ id: string }>();

  const connectorQuery = useQuery({
    queryKey: ["connector-definitions", id],
    queryFn: () => api.get(`/connector-definitions/${id}`).then((r) => r.data),
  });
  const { data: connector, isLoading } = connectorQuery;

  const usageQuery = useQuery({
    queryKey: ["connector-definitions", id, "usage"],
    queryFn: () => api.get(`/connector-definitions/${id}/usage`).then((r) => r.data),
    enabled: !!id,
  });
  const usageRaw = usageQuery.data;
  const usageFailed = loadFailed(usageQuery);
  const usage: UsageItem[] = Array.isArray(usageRaw) ? usageRaw : Array.isArray(usageRaw?.value) ? usageRaw.value : [];

  if (isLoading) {
    return (
      <Page>
        <Skeleton className="h-4 w-24" />
        <Skeleton className="h-8 w-64" />
        <Skeleton className="h-56 w-full" />
      </Page>
    );
  }
  if (!connector) {
    return (
      <Page>
        <DetailLoadError
          error={connectorQuery.error}
          what="Connector"
          backTo="/connectors"
          backLabel="Back to connectors"
          onRetry={() => connectorQuery.refetch()}
        />
      </Page>
    );
  }

  const usageColumns: DataTableColumn<UsageItem>[] = [
    { id: "name", header: "Name", cell: (u) => <span className="font-medium">{u.name}</span>, mobile: "primary" },
    { id: "type", header: "Type", cell: (u) => <Badge variant="outline">{u.type === "source" ? "Source" : "Destination"}</Badge>, mobile: "secondary", mobileLabel: "Type", width: "120px" },
    { id: "status", header: "Status", cell: (u) => <ResourceStatusBadge status={u.status} variant="dot" size="sm" />, mobile: "status", width: "120px" },
  ];

  return (
    <Page>
      <PageHeader
        back={{ to: "/connectors", label: "Connectors" }}
        icon={<SystemIcon type={connector.connector_type} category={connector.category} size={20} />}
        title={connector.connector_name}
        meta={
          <>
            <ResourceStatusBadge status={connector.is_active ? "active" : "inactive"} size="sm" />
            <Badge variant="outline">{connector.category === "source" ? "Source" : "Destination"}</Badge>
            {connector.latest_version && <Badge variant="mono">v{connector.latest_version}</Badge>}
            <CopyableId value={connector.connector_id ?? id ?? ""} label="connector ID" />
          </>
        }
      />

      <Tabs defaultValue="overview">
        <TabsList>
          <TabsTrigger value="overview">Overview</TabsTrigger>
          <TabsTrigger value="defaults">Defaults</TabsTrigger>
          <TabsTrigger value="usage">In use{usageQuery.data !== undefined ? ` (${usage.length})` : ""}</TabsTrigger>
        </TabsList>

        <TabsContent value="overview" className="space-y-6 pt-2">
          <Section variant="panel" title="Details">
            <KeyValue
              columns={3}
              items={[
                { label: "Type", value: connector.connector_type, mono: true },
                { label: "Category", value: connector.category === "source" ? "Source" : "Destination" },
                { label: "Version", value: connector.latest_version ? `v${connector.latest_version}` : null, mono: true },
                ...(connector.documentation_url
                  ? [
                      {
                        label: "Documentation",
                        value: (
                          <a href={connector.documentation_url} target="_blank" rel="noopener noreferrer" className="inline-flex items-center gap-1 text-accent-text hover:underline">
                            Open docs
                            <ExternalLink className="size-3.5" aria-hidden="true" />
                          </a>
                        ),
                      },
                    ]
                  : []),
              ]}
            />
          </Section>

          <div className="grid grid-cols-1 gap-6 lg:grid-cols-2">
            <Section variant="panel" title="Required fields">
              {connector.required_fields?.length > 0 ? (
                <div className="flex flex-wrap gap-1.5">
                  {connector.required_fields.map((f: string) => (
                    <Badge key={f} variant="mono">
                      {f}
                    </Badge>
                  ))}
                </div>
              ) : (
                <p className="text-ui text-muted-foreground">None defined.</p>
              )}
            </Section>
            <Section variant="panel" title="Optional fields">
              {connector.optional_fields?.length > 0 ? (
                <div className="flex flex-wrap gap-1.5">
                  {connector.optional_fields.map((f: string) => (
                    <Badge key={f} variant="outline" className="font-mono">
                      {f}
                    </Badge>
                  ))}
                </div>
              ) : (
                <p className="text-ui text-muted-foreground">None defined.</p>
              )}
            </Section>
          </div>
        </TabsContent>

        <TabsContent value="defaults" className="space-y-6 pt-2">
          <p className="text-sm text-muted-foreground">
            Stored with the connector for information. No worker reads these values: the settings of a source, a destination and a connection
            decide how data is copied.
          </p>
          <CodeBlock title="default_config" language="json" code={connector.default_config ?? {}} />
          <CodeBlock title="default_resource_limits" language="json" code={connector.default_resource_limits ?? {}} />
        </TabsContent>

        <TabsContent value="usage" className="pt-2">
          <Section variant="panel" flush title="Resources using this connector">
            <DataTable
              variant="bare"
              caption="Resources using this connector"
              data={usage}
              columns={usageColumns}
              loading={usageQuery.isLoading && !usageFailed}
              error={usageFailed ? (usageQuery.error ?? true) : undefined}
              onRetry={() => usageQuery.refetch()}
              rowKey={(u) => u.id}
              rowHref={(u) => (u.type === "source" ? `/sources/${u.id}` : `/destinations/${u.id}`)}
              empty={
                <EmptyState
                  variant="plain"
                  size="sm"
                  icon={<Plug />}
                  title="Not in use yet"
                  description={`No ${connector.category === "source" ? "sources" : "destinations"} use ${connector.connector_name}.`}
                />
              }
            />
          </Section>
        </TabsContent>
      </Tabs>
    </Page>
  );
}
