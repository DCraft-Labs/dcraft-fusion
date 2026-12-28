import { DetailLoadError } from "@/components/ui/error-state";
import { useCapturedType } from "@/pages/monitoring/components/live";
import { useTransformCheck } from "@/pages/platform/contracts/use-transform-check";
import { useParams, useNavigate } from "react-router-dom";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { Plus, Table2, Zap } from "lucide-react";
import { useWhenChanged } from "@/hooks/use-when-changed";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { EmptyState } from "@/components/ui/empty-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Skeleton, SkeletonText } from "@/components/ui/skeleton";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { findConnector, useConnectTypes } from "@/pages/connect/api";
import { ALL_COLUMNS, arriving, choiceKey, choicePayload, useChoiceRule, useSavedChoices } from "./components/column-choice";
import { buildTransformSpec, countStreamTransforms, splitSavedSteps, stepsRunBy, type ColumnMeta } from "./components/transform-steps";
import { useUnsavedGuard } from "./components/unsaved-guard";
import { AddTablesPanel } from "./edit/AddTablesPanel";
import { ConfigForm } from "./edit/ConfigForm";
import { StreamCard } from "./edit/StreamCard";
import { keyColumns, streamSnapshot, type EditStreamState, type NewTable, type SourceTable, type TableRules } from "./edit/model";
import { tableNameFor, toColumns } from "./wizard/model";
import { tableOf, type ConnectionRecord, type SchemaRecord, type StreamRecord } from "@/lib/records";

export function EditConnectionPage() {
  const { id } = useParams<{ id: string }>();
  const navigate = useNavigate();
  const queryClient = useQueryClient();

  const [form, setForm] = useState({
    name: "",
    parallelism: "",
  });

  const [editStreams, setEditStreams] = useState<EditStreamState[]>([]);
  const [addTableOpen, setAddTableOpen] = useState(false);
  const [selectedNew, setSelectedNew] = useState<Record<string, boolean>>({});
  const [pendingConfigs, setPendingConfigs] = useState<Record<string, NewTable>>({});

  const [formBaseline, setFormBaseline] = useState<string | null>(null);
  const settingsDirty = formBaseline !== null && JSON.stringify(form) !== formBaseline;
  const streamsDirty = editStreams.some((s) => s.saved_snapshot !== streamSnapshot(s));
  const selectedNewCount = Object.values(selectedNew).filter(Boolean).length;
  const { bypass, dialog: leaveDialog } = useUnsavedGuard(settingsDirty || streamsDirty || selectedNewCount > 0);

  /** After a save: leave if nothing else is pending, otherwise stay so nothing is thrown away. */
  const finishSave = (message: string, otherEditsPending: boolean) => {
    if (otherEditsPending) {
      notify.success(message, { description: "Your other unsaved changes are still here." });
      return;
    }
    notify.success(message);
    bypass(() => navigate(`/connections/${id}`));
  };

  const { data: connection, isLoading, error: loadError, refetch } = useQuery({
    queryKey: ["connections", id],
    queryFn: () => api.get<ConnectionRecord>(`/connections/${id}`).then((r) => r.data),
    enabled: !!id,
  });

  const { data: streamsData } = useQuery({
    queryKey: ["streams", id],
    queryFn: () => api.get(`/connections/${id}/streams`).then((r) => r.data),
    enabled: !!id,
  });

  const { data: sourceData, isFetched: sourceFetched } = useQuery({
    queryKey: ["sources", connection?.source_id],
    queryFn: () => api.get(`/sources/${connection!.source_id}`).then((r) => r.data),
    enabled: !!connection?.source_id,
  });

  const { data: liveSchemas } = useQuery({
    queryKey: ["sources", connection?.source_id, "schemas"],
    queryFn: () => api.get(`/sources/${connection!.source_id}/schemas`).then((r) => r.data),
    enabled: !!connection?.source_id,
  });

  const { data: types } = useConnectTypes();
  const sourceConnector = findConnector(types, "source", sourceData?.connector_definition_type);
  const captured = useCapturedType(connection?.source?.connector_type);
  const destConnector = findConnector(types, "destination", connection?.destination?.connector_type);
  const cursor = sourceConnector?.cursor;
  const choiceRule = useChoiceRule(connection?.source_id, connection?.destination_id);
  const { data: savedChoices, isFetched: choicesFetched } = useSavedChoices(id);
  const rules: TableRules = { cursor: cursor && cursor !== "none" ? cursor : null, runBy: stepsRunBy(connection?.destination?.connector_type, destConnector), connectionId: id!, columns: choiceRule };
  const withoutCursor = rules.cursor === "required" ? editStreams.find((s) => s.is_enabled && !s.cursor_field) : undefined;
  const destTableFor = (t: SourceTable) => (sourceConnector && !t.schema ? tableNameFor(t.table) : t.table);

  useWhenChanged([connection], () => {
    // A background refetch must not overwrite what was typed.
    if (connection && !settingsDirty) {
      const next = {
        name: connection.connection_name ?? "",
        parallelism: String(connection.resource_limits?.parallelism ?? ""),
      };
      setForm(next);
      setFormBaseline(JSON.stringify(next));
    }
  });

  const sourceTables: SourceTable[] = (liveSchemas?.schemas ?? sourceData?.discovery_cache?.schemas ?? []).flatMap(
    (sc: SchemaRecord) =>
      (sc.tables ?? []).map((tbl): SourceTable => {
        const schema = sc.schema_name ?? "";
        const table = tbl.table_name ?? tbl.name ?? "";
        return {
          key: schema ? `${schema}.${table}` : table,
          schema,
          table,
          columns: toColumns(tbl.columns),
        };
      }),
  );
  const getColumnsForTable = (schema: string, table: string): ColumnMeta[] =>
    sourceTables.find((t) => t.table === table && (!schema || !t.schema || t.schema === schema) && t.columns.length > 0)
      ?.columns ?? [];

  // Build the editor state only once the source (and so the column list) has settled;
  // building it earlier drops every saved column transform.
  useWhenChanged([connection, streamsData, sourceData, sourceFetched, choicesFetched], () => {
    if (!connection || !sourceFetched || !choicesFetched) return;
    const streams: StreamRecord[] = Array.isArray(streamsData) ? streamsData : streamsData?.streams ?? [];
    if (streams.length === 0) return;
    setEditStreams((prev) => {
      const existing = new Map(prev.map((s) => [s.stream_id, s]));
      return streams.map((s): EditStreamState => {
        const current = existing.get(s.stream_id);
        // Keep what the user has already edited.
        if (current) return current;
        const rawCols = getColumnsForTable(
          s.source_schema_name ?? "",
          tableOf(s),
        );
        const savedChoice = savedChoices?.find((c) => c.stream_id === s.stream_id);
        const choice = savedChoice && !savedChoice.never_applied ? { columns: savedChoice.columns, renames: savedChoice.renames } : undefined;
        // Steps name columns as they arrive, this editor as they are at the source.
        const nameOf = (column: string) => choice?.renames[column] ?? column;
        const saved = splitSavedSteps(
          s.transform_overrides,
          rawCols.map((c) => nameOf(c.column_name)),
        );
        const columns: ColumnMeta[] = rawCols.map((col) => ({
          ...col,
          transforms: saved.byColumn.get(nameOf(col.column_name)) ?? [],
        }));
        const loaded: EditStreamState = {
          stream_id: s.stream_id,
          stream_name: s.stream_name ?? tableOf(s),
          source_schema_name: s.source_schema_name ?? "",
          destination_table_name: s.destination_table_name ?? s.stream_name ?? tableOf(s),
          destination_schema_name: s.destination_schema_name ?? "",
          primary_keys: Array.isArray(s.primary_keys) ? s.primary_keys : [],
          cursor_field: s.cursor_field ?? "",
          is_enabled: s.is_enabled !== false,
          columns,
          choice,
          saved_choice: savedChoice,
          expanded: false,
          orphan_steps: saved.orphans,
          saved_spec: JSON.stringify(
            buildTransformSpec(arriving(columns, choice), saved.orphans) ?? {},
          ),
        };
        return { ...loaded, saved_snapshot: streamSnapshot(loaded) };
      });
    });
  });

  const updateStream = (streamId: string, patch: Partial<EditStreamState>) =>
    setEditStreams((prev) => prev.map((s) => (s.stream_id === streamId ? { ...s, ...patch } : s)));

  const updateMutation = useMutation({
    mutationFn: async () => {
      const sent = JSON.stringify(form);
      await api.patch(`/connections/${id}`, {
        connection_name: form.name,
        // The server replaces this object, so start from the saved one: batch and
        // committer settings have no field here and must survive.
        resource_limits: {
          ...(connection?.resource_limits ?? {}),
          parallelism: form.parallelism ? parseInt(form.parallelism, 10) : undefined,
        },
      });
      return sent;
    },
    onSuccess: (sent) => {
      setFormBaseline(sent);
      queryClient.invalidateQueries({ queryKey: ["connections", id] });
      finishSave("Connection updated", streamsDirty || selectedNewCount > 0);
    },
  });

  const check = useTransformCheck(id);

  /** The settings that decide what is written; the server checks them before they are saved. */
  const settingsOf = (s: EditStreamState) => {
    const spec = buildTransformSpec(arriving(s.columns, s.choice), s.orphan_steps) ?? {};
    return {
      primary_keys: s.primary_keys.length ? s.primary_keys : undefined,
      ...(rules.cursor && { cursor_field: s.cursor_field || null }),
      // Sent only when it changed, because another choice loads the table again.
      ...(s.choice && (s.saved_choice?.never_applied || choiceKey(s.choice) !== choiceKey(s.saved_choice ?? ALL_COLUMNS)) && choicePayload(s.choice)),
      // Only rewrite transforms the user actually changed.
      transform_steps: JSON.stringify(spec) === s.saved_spec ? undefined : spec,
    };
  };

  const saveStreamsMutation = useMutation({
    mutationFn: async () => {
      const changed = editStreams.filter((s) => s.saved_snapshot !== streamSnapshot(s));
      if (!(await check.agree(changed.map((s) => ({ stream_id: s.stream_id, ...settingsOf(s) }))))) return null;
      const sent = new Map<string, Pick<EditStreamState, "saved_spec" | "saved_snapshot">>();
      for (const s of editStreams) {
        const spec =
          buildTransformSpec(arriving(s.columns, s.choice), s.orphan_steps) ?? {};
        await api.patch(`/connections/${id}/streams/${s.stream_id}`, {
          is_enabled: s.is_enabled,
          destination_table_name: s.destination_table_name || undefined,
          destination_schema_name: s.destination_schema_name || undefined,
          ...settingsOf(s),
        });
        sent.set(s.stream_id, { saved_spec: JSON.stringify(spec), saved_snapshot: streamSnapshot(s) });
      }
      return sent;
    },
    onSuccess: (sent) => {
      if (!sent) return; // the person decided not to save
      setEditStreams((prev) => prev.map((s) => ({ ...s, ...sent.get(s.stream_id) })));
      queryClient.invalidateQueries({ queryKey: ["streams", id] });
      queryClient.invalidateQueries({ queryKey: ["capture", "columns", id] });
      queryClient.invalidateQueries({ queryKey: ["connections", id, "streams"] });
      finishSave("Tables saved", settingsDirty || selectedNewCount > 0);
    },
  });

  const addStreamsMutation = useMutation({
    mutationFn: async () => {
      const added = sourceTables.filter((t) => selectedNew[t.key]).map((t) => {
        const { key, schema, table, columns: found } = t;
        const cfg = pendingConfigs[key];
        const columns = cfg?.columns ?? found;
        const pks = cfg?.primary_keys?.length ? cfg.primary_keys : keyColumns(columns);
        const spec = buildTransformSpec(arriving(columns, cfg?.choice));
        return {
          source_table_name: table,
          source_schema_name: schema || undefined,
          destination_table_name: cfg?.dest_table || destTableFor(t),
          destination_schema_name: cfg?.dest_schema || schema || undefined,
          primary_keys: pks,
          ...(rules.cursor && { cursor_field: cfg?.cursor_field || null }),
          ...choicePayload(cfg?.choice),
          transform_steps: spec ?? {},
        };
      });
      if (!(await check.agree(added))) return false;
      for (const t of added) await api.post(`/connections/${id}/streams`, { ...t, stream_name: t.source_table_name, is_enabled: true });
      return true;
    },
    onSuccess: (saved) => {
      if (!saved) return;
      queryClient.invalidateQueries({ queryKey: ["streams", id] });
      queryClient.invalidateQueries({ queryKey: ["connections", id, "streams"] });
      notify.success("Tables added");
      setSelectedNew({});
      setAddTableOpen(false);
      setPendingConfigs({});
    },
  });

  if (isLoading) {
    return (
      <Page width="medium">
        <Skeleton className="h-4 w-28" />
        <Skeleton className="h-7 w-64" />
        <SkeletonText lines={5} />
      </Page>
    );
  }

  if (!connection) {
    return (
      <Page width="medium">
        <DetailLoadError error={loadError} what="Connection" backTo="/connections" backLabel="Back to connections" onRetry={() => refetch()} />
      </Page>
    );
  }

  const existingKeys = new Set(
    editStreams.map((s) => (s.source_schema_name ? `${s.source_schema_name}.${s.stream_name}` : s.stream_name)),
  );
  const addableTables = sourceTables.filter((t) => !existingKeys.has(t.key));

  const totalTransforms = editStreams.reduce(
    (sum, s) => sum + countStreamTransforms(s.columns),
    0,
  );

  return (
    <Page width="medium">
      <PageHeader
        back={{ to: `/connections/${id}`, label: connection.connection_name }}
        title={`Edit ${connection?.connection_name ?? "connection"}`}
      />

      <Tabs defaultValue="streams">
        <TabsList>
          <TabsTrigger value="streams">Tables and transforms ({editStreams.length})</TabsTrigger>
          <TabsTrigger value="config">Configuration</TabsTrigger>
        </TabsList>

        <TabsContent value="streams" className="space-y-4">
          <div className="flex flex-wrap items-center justify-between gap-3">
            <p className="text-ui text-muted-foreground">
              Expand a table to edit destination mapping or per-column transforms.
            </p>
            <div className="flex flex-wrap items-center gap-2">
              {totalTransforms > 0 && (
                <Badge variant="default">
                  <Zap />
                  {totalTransforms} transform{totalTransforms === 1 ? "" : "s"}
                </Badge>
              )}
              <Button size="sm" variant="outline" onClick={() => setAddTableOpen(!addTableOpen)}>
                <Plus />
                Add tables
              </Button>
              <Button
                size="sm"
                loading={saveStreamsMutation.isPending}
                disabled={!!withoutCursor}
                aria-describedby={withoutCursor ? "save-blocked" : undefined}
                onClick={() => saveStreamsMutation.mutate()}
              >
                Save tables
              </Button>
            </div>
          </div>

          {withoutCursor && (
            <p id="save-blocked" className="text-ui text-muted-foreground">
              Expand {withoutCursor.stream_name} and choose its cursor column to save.
            </p>
          )}
          {saveStreamsMutation.isError && (
            <InlineAlert tone="error" title="Could not save streams">
              {formatApiDetail(saveStreamsMutation.error)}
            </InlineAlert>
          )}

          {editStreams.length === 0 ? (
            <EmptyState
              icon={<Table2 />}
              size="sm"
              title="No tables chosen"
              description="Add tables from the source schema to start copying them."
              action={
                <Button size="sm" variant="outline" onClick={() => setAddTableOpen(true)}>
                  <Plus />
                  Add tables
                </Button>
              }
            />
          ) : (
            <div className="space-y-2">
              {editStreams.map((stream) => (
                <StreamCard
                  key={stream.stream_id}
                  stream={stream}
                  rules={rules}
                  onChange={(patch) => updateStream(stream.stream_id, patch)}
                />
              ))}
            </div>
          )}

          {addTableOpen && (
            <AddTablesPanel
              tables={addableTables}
              rules={rules}
              destTableFor={destTableFor}
              discovered={sourceTables.length > 0}
              selected={selectedNew}
              onSelect={setSelectedNew}
              settings={pendingConfigs}
              onSettings={(key, cfg) => setPendingConfigs((prev) => ({ ...prev, [key]: cfg }))}
              onAdd={() => addStreamsMutation.mutate()}
              adding={addStreamsMutation.isPending}
              sourceId={connection?.source_id}
              error={addStreamsMutation.error}
            />
          )}
        </TabsContent>

        <TabsContent value="config">
          <ConfigForm
            form={form}
            hasParallelism={!sourceConnector && !destConnector && !captured}
            onChange={setForm}
            onSave={() => updateMutation.mutate()}
            onCancel={() => navigate(`/connections/${id}`)}
            saving={updateMutation.isPending}
            error={updateMutation.error}
          />
        </TabsContent>
      </Tabs>
      {check.dialog}
      {leaveDialog}
    </Page>
  );
}
