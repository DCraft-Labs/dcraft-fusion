import { useNavigate } from "react-router-dom";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { EmptyState } from "@/components/ui/empty-state";
import { ErrorState } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Skeleton } from "@/components/ui/skeleton";
import { WizardFooter } from "@/components/ui/wizard-footer";
import { useUnsavedGuard } from "@/pages/connections/components/unsaved-guard";
import { checkSaved, findConnector, settingsOf, typeOf, useConnectTypes, type Category, type Connector, type SystemRow } from "./api";
import { SystemFormFields } from "./SystemFormFields";
import { SystemIcon } from "./SystemIcon";
import { useSystemForm, type Settings } from "./settings";

interface EditSystemProps {
  category: Category;
  id: string;
  name: string;
  row: SystemRow;
}

/** Edits a source or destination that the connect service handles. */
export function EditSystem({ category, id, name, row }: EditSystemProps) {
  const types = useConnectTypes();
  const connector = findConnector(types.data, category, typeOf(row));
  const header = {
    back: { to: `/${category}s/${id}`, label: name },
    icon: <SystemIcon type={typeOf(row)} category={category} size={20} />,
    title: `Edit ${name}`,
  };

  return (
    <Page width="medium">
      <PageHeader {...header} />
      {connector ? (
        <EditForm key={id} connector={connector} id={id} name={name} settings={settingsOf(row) ?? {}} />
      ) : types.isLoading ? (
        <Skeleton className="h-72 w-full" />
      ) : types.data ? (
        <EmptyState title="This type is no longer available" description="The server does not offer it, so its settings cannot be changed here." />
      ) : (
        <ErrorState title="Couldn't load the form" error={types.error} onRetry={() => types.refetch()} retrying={types.isFetching} />
      )}
    </Page>
  );
}

function EditForm({ connector, id, name, settings }: { connector: Connector; id: string; name: string; settings: Settings }) {
  const { category } = connector;
  const detail = `/${category}s/${id}`;
  const label = category === "source" ? "Source" : "Destination";
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const form = useSystemForm(connector, { name, settings });
  const { bypass, dialog } = useUnsavedGuard(form.dirty);

  const save = useMutation({
    mutationFn: async () => {
      await api.patch(`/connect${detail}`, { name: form.name.trim(), settings: form.settings });
      // Otherwise the page would still show the result of the old settings.
      return checkSaved(category, id).catch((err) => ({ ok: false, message: formatApiDetail(err) }));
    },
    onSuccess: (check) => {
      queryClient.invalidateQueries({ queryKey: [`${category}s`] });
      if (check.ok) notify.success(`${label} saved and reachable`);
      else notify.error(`${label} saved, but not reachable`, { description: check.message });
      bypass(() => navigate(detail));
    },
  });

  return (
    <>
      <SystemFormFields form={form} savedId={id} />
      {save.isError && (
        <InlineAlert tone="error" title={`Could not save the ${category}`}>
          {formatApiDetail(save.error)}
        </InlineAlert>
      )}
      <WizardFooter
        start={
          <Button variant="outline" onClick={() => navigate(detail)}>
            Cancel
          </Button>
        }
      >
        <Button
          onClick={() => {
            if (form.attempt()) save.mutate();
          }}
          loading={save.isPending}
          disabled={!form.dirty}
        >
          Save and test
        </Button>
      </WizardFooter>
      {dialog}
    </>
  );
}
