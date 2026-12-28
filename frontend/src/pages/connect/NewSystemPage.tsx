import { useState } from "react";
import { useNavigate, useParams } from "react-router-dom";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { Radar } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import { notify } from "@/lib/toast";
import { formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { EmptyState } from "@/components/ui/empty-state";
import { ErrorState } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Section } from "@/components/ui/section";
import { Skeleton } from "@/components/ui/skeleton";
import { Stepper } from "@/components/ui/stepper";
import { WizardFooter } from "@/components/ui/wizard-footer";
import { discardRecord } from "@/pages/connections/components/drafts";
import { useUnsavedGuard } from "@/pages/connections/components/unsaved-guard";
import { TestOutcome } from "@/pages/connectors/components/TestOutcome";
import { checkSaved, findConnector, useConnectTypes, type Category, type Connector } from "./api";
import { SystemFormFields } from "./SystemFormFields";
import { SystemIcon } from "./SystemIcon";
import { useSystemForm, type Settings } from "./settings";

const STEPS = [
  { id: "connector", label: "Connector" },
  { id: "configure", label: "Configure" },
  { id: "discover", label: "Discover tables" },
];

export const NewSourceSystemPage = () => <NewSystemPage category="source" />;
export const NewDestinationSystemPage = () => <NewSystemPage category="destination" />;

/** A new source or destination of any type that the server describes. */
function NewSystemPage({ category }: { category: Category }) {
  const { type } = useParams<{ type: string }>();
  const types = useConnectTypes();
  const connector = findConnector(types.data, category, type);

  if (connector) return <NewSystem key={`${category}-${type}`} connector={connector} />;
  return (
    <Page width="medium">
      <PageHeader back={{ to: `/${category}s/new`, label: "All types" }} title={`New ${category}`} />
      {types.isLoading && !loadFailed(types) ? (
        <Skeleton className="h-72 w-full" />
      ) : types.data ? (
        <EmptyState title="This type is not available" description="The server does not offer it. Choose another type." />
      ) : (
        <ErrorState title="Couldn't load this type" error={types.error} onRetry={() => types.refetch()} retrying={types.isFetching} />
      )}
    </Page>
  );
}

interface Created {
  id: string;
  name: string;
  settings: Settings;
}

interface Found {
  schemas: { schema_name: string; tables: { table_name: string; row_count?: number | null }[] }[];
}

function NewSystem({ connector }: { connector: Connector }) {
  const { category } = connector;
  const kind = category === "source" ? "sources" : "destinations";
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const form = useSystemForm(connector, null);
  const [created, setCreated] = useState<Created | null>(null);
  const [step, setStep] = useState(1);

  const { bypass, dialog } = useUnsavedGuard(
    !!created || form.dirty,
    created
      ? {
          title: "Leave setup?",
          description: `"${created.name}" has already been saved. Keep it, or delete it. Changes made since it was saved are lost.`,
          leaveLabel: `Keep ${category}`,
          discard: { label: `Delete ${category}`, run: () => discardRecord(kind, created.id, created.name) },
        }
      : { title: `Discard this ${category}?`, description: "Nothing has been saved yet." },
  );

  const check = useMutation({ mutationFn: (id: string) => checkSaved(category, id) });
  const discover = useMutation({
    mutationFn: (id: string) => api.post<Found>(`/sources/${id}/discover-schemas`).then((r) => r.data),
  });

  const testAndDiscover = async (id: string) => {
    discover.reset();
    if ((await check.mutateAsync(id)).ok) await discover.mutateAsync(id);
  };

  const save = useMutation({
    mutationFn: async () => {
      const name = form.name.trim();
      const { data } = created
        ? await api.patch<Created>(`/connect/${kind}/${created.id}`, { name, settings: form.settings })
        : await api.post<Created>(`/connect/${kind}`, { name, connector_type: connector.connector_type, settings: form.settings });
      return data;
    },
    onSuccess: async (saved) => {
      setCreated(saved);
      form.accept(saved);
      queryClient.invalidateQueries({ queryKey: [kind] });
      if (category === "source") {
        setStep(2);
        // Both mutations show their own errors in the next step.
        await testAndDiscover(saved.id).catch(() => {});
        return;
      }
      await check.mutateAsync(saved.id).then(
        (r) => (r.ok ? notify.success("Destination created and reachable") : notify.error("Destination created, but not reachable", { description: r.message })),
        (err) => notify.error("Destination created, but it could not be tested", { description: formatApiDetail(err) }),
      );
      bypass(() => navigate(`/destinations/${saved.id}`));
    },
  });

  const tables = (discover.data?.schemas ?? []).flatMap((s) => s.tables.map((t) => ({ ...t, schema: s.schema_name })));
  const busy = check.isPending || discover.isPending;

  return (
    <Page width="medium">
      <PageHeader
        back={{ to: `/${kind}`, label: category === "source" ? "Sources" : "Destinations" }}
        icon={<SystemIcon type={connector.connector_type} category={category} size={20} />}
        title={`New ${category}: ${connector.name}`}
      />
      <Stepper
        steps={category === "source" ? STEPS : STEPS.slice(0, 2)}
        current={step}
        onStepClick={(i) => (i === 0 ? navigate(`/${kind}/new`) : i < step && setStep(i))}
      />

      {step === 1 && (
        <>
          <SystemFormFields form={form} savedId={created?.id} />
          {save.isError && (
            <InlineAlert tone="error" title={`Could not save the ${category}`}>
              {formatApiDetail(save.error)}
            </InlineAlert>
          )}
        </>
      )}

      {step === 2 && (
        <Section
          variant="panel"
          title="Test and discover"
          description="You choose what to copy when you create a connection."
        >
          <div className="space-y-4">
            {(check.data || check.error) && <TestOutcome subject="Source" data={check.data} error={check.error} />}
            {discover.isError && (
              <InlineAlert tone="error" title="Discovery failed">
                {formatApiDetail(discover.error)}
              </InlineAlert>
            )}
            {discover.isSuccess && (
              <p className="num text-ui text-muted-foreground">
                {tables.length === 0 ? "Nothing to copy was found. Check the settings." : `${formatNumber(tables.length)} found.`}
              </p>
            )}
            {tables.length > 0 && (
              <ul className="max-h-72 divide-y divide-border-subtle overflow-y-auto rounded-lg border border-border">
                {tables.map((t) => (
                  <li key={`${t.schema}.${t.table_name}`} className="flex min-h-10 items-center gap-3 px-3.5 py-2">
                    <span className="min-w-0 break-all font-mono text-xs text-foreground">
                      {t.schema && <span className="text-muted-foreground">{t.schema}.</span>}
                      {t.table_name}
                    </span>
                    {t.row_count != null && (
                      <span className="num ml-auto shrink-0 text-xs text-muted-foreground">{formatNumber(t.row_count)} rows</span>
                    )}
                  </li>
                ))}
              </ul>
            )}
            <Button variant="outline" loading={busy} onClick={() => created && testAndDiscover(created.id).catch(() => {})}>
              <Radar />
              {check.isPending ? "Testing" : discover.isPending ? "Discovering" : "Run again"}
            </Button>
          </div>
        </Section>
      )}

      <WizardFooter
        start={
          <Button variant="outline" onClick={() => (step === 2 ? setStep(1) : navigate(`/${kind}/new`))}>
            Back
          </Button>
        }
      >
        {step === 1 ? (
          <Button
            onClick={() => {
              if (form.attempt()) save.mutate();
            }}
            loading={save.isPending}
          >
            {created ? `Save ${category}` : `Create ${category}`}
          </Button>
        ) : (
          <Button disabled={busy} onClick={() => bypass(() => navigate(`/sources/${created?.id}`))}>
            Finish
          </Button>
        )}
      </WizardFooter>
      {dialog}
    </Page>
  );
}
