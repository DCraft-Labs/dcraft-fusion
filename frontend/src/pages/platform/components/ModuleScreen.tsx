import { useState, type ReactNode } from "react";
import { Power } from "lucide-react";
import { loadFailed } from "@/lib/query-client";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { EmptyState } from "@/components/ui/empty-state";
import { ErrorState } from "@/components/ui/error-state";
import { Page } from "@/components/ui/page";
import { PageHeader, type PageAction } from "@/components/ui/page-header";
import { Skeleton } from "@/components/ui/skeleton";
import { useCan, useModules, useSaveModule } from "../api";
import { MODULE_LABEL } from "../labels";
import type { ModuleName } from "../types";

interface ModuleScreenProps {
  module: ModuleName;
  /** The one question this screen answers. */
  question: string;
  /** What switching the module on starts, shown while it is off. */
  whenOn: string;
  /** What stops when it is switched off. */
  whenOff: string;
  title?: ReactNode;
  back?: { to: string; label: string };
  meta?: ReactNode;
  actions?: ReactNode;
  secondaryActions?: PageAction[];
  children: ReactNode;
}

/** Frame of a module's screen. Its content is shown, and its requests are sent, only while the module is on. */
export function ModuleScreen({
  module, question, whenOn, whenOff, title, back, meta, actions, secondaryActions = [], children,
}: ModuleScreenProps) {
  const modules = useModules();
  const save = useSaveModule(module);
  const canWrite = useCan("platform:write");
  const [switchingOff, setSwitchingOff] = useState(false);
  const name = MODULE_LABEL[module];
  const on = modules.data?.find((m) => m.module === module)?.enabled;

  return (
    <Page>
      <PageHeader
        title={title ?? name}
        description={title ? undefined : question}
        back={back}
        meta={on ? meta : undefined}
        actions={on ? actions : undefined}
        secondaryActions={
          on && canWrite && !title
            ? [
                ...secondaryActions,
                {
                  label: `Switch off ${name}`,
                  icon: <Power />,
                  destructive: true,
                  onSelect: () => setSwitchingOff(true),
                },
              ]
            : secondaryActions
        }
      />
      {loadFailed(modules) ? (
        <ErrorState
          error={modules.error}
          title="Couldn't tell whether this module is on"
          onRetry={() => modules.refetch()}
          retrying={modules.isFetching}
        />
      ) : on === undefined ? (
        <Skeleton className="h-64 w-full" />
      ) : on ? (
        children
      ) : (
        <EmptyState
          icon={<Power />}
          title={`${name} is switched off`}
          description={canWrite ? whenOn : `${whenOn} Ask someone who may change platform settings to switch it on.`}
          action={
            canWrite && (
              <Button loading={save.isPending} onClick={() => save.mutate({ enabled: true })}>
                Switch on
              </Button>
            )
          }
        />
      )}
      <ConfirmDialog
        open={switchingOff}
        onOpenChange={setSwitchingOff}
        title={`Switch off ${name}?`}
        description={`${whenOff} Its settings and history are kept.`}
        confirmLabel="Switch off"
        loading={save.isPending}
        onConfirm={() => save.mutateAsync({ enabled: false })}
      />
    </Page>
  );
}
