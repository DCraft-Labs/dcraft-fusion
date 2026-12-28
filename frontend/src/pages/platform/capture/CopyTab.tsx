import { useState } from "react";
import { formatApiDetail } from "@/lib/api-errors";
import { Button } from "@/components/ui/button";
import { ErrorState } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { KeyValue } from "@/components/ui/key-value";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { Skeleton } from "@/components/ui/skeleton";
import { useSavedChoices } from "@/pages/connections/components/column-choice";
import { useCan } from "../api";
import { useCopySettings, useSaveCopySettings, type CopySettings, type CopyState } from "./api";
import { copyProblem } from "./copy-ways";
import { CopyFields } from "./CopyFields";
import { ReloadTables } from "./ReloadTables";
import { OutboxTables } from "./OutboxTables";

interface CopyTabProps {
  connectionId: string;
  status: string;
  sourceType?: string;
  /** The connect service loads whole tables only. */
  wholeOnly: boolean;
  tableNames: Map<string, string>;
}

export function CopyTab({ connectionId, status, sourceType, wholeOnly, tableNames }: CopyTabProps) {
  const settings = useCopySettings(connectionId);
  const canWrite = useCan("connections:update");
  if (settings.isError && !settings.data) {
    return <ErrorState title="Couldn't load how this connection copies" error={settings.error} onRetry={() => settings.refetch()} />;
  }
  if (!settings.data) return <Skeleton className="h-64 w-full rounded-lg" />;
  const saved = settings.data;
  return (
    <div className="space-y-4">
      {saved.copy_mode === "once" && <Copies state={saved} running={status === "active"} />}
      <SettingsForm key={JSON.stringify(saved)} connectionId={connectionId} saved={saved} status={status} sourceType={sourceType} canWrite={canWrite} />
      <ColumnsLeftOut connectionId={connectionId} tableNames={tableNames} />
      {!wholeOnly && <OutboxTables connectionId={connectionId} canWrite={canWrite} />}
      {canWrite && status !== "draft" && saved.copy_mode !== "changes" && <ReloadTables connectionId={connectionId} wholeOnly={wholeOnly} />}
    </div>
  );
}

function Copies({ state, running }: { state: CopyState; running: boolean }) {
  return (
    <Section variant="panel" title="Copies">
      <KeyValue
        columns={2}
        items={[
          { label: "Last copy", value: state.last_copy_at ? <RelativeTime date={state.last_copy_at} /> : "Not finished yet" },
          { label: "Next copy", value: running ? "Running now" : state.next_copy_at ? <RelativeTime date={state.next_copy_at} /> : "When you start it" },
        ]}
      />
    </Section>
  );
}

const sameSettings = (a: CopySettings, b: CopySettings) =>
  a.copy_mode === b.copy_mode && a.repeat_minutes === b.repeat_minutes && a.next_copy_at === b.next_copy_at && a.on_breaking_change === b.on_breaking_change;

/** What saving does right away, beyond the setting itself. */
function effect(from: CopyState, to: CopySettings, status: string): string | null {
  if (status === "draft" || from.copy_mode === to.copy_mode) return null;
  if (to.copy_mode === "follow") return "Saving copies every table again, because changes were not all followed until now.";
  if (to.copy_mode === "once") return "Saving stops following changes. The copy stays as it is until you start the next one.";
  return status === "active" ? "Saving ends a first copy that is still running." : "Changes since the last copy are not copied.";
}

function SettingsForm({ connectionId, saved, status, sourceType, canWrite }: { connectionId: string; saved: CopyState; status: string; sourceType?: string; canWrite: boolean }) {
  const { copy_mode, repeat_minutes, next_copy_at, on_breaking_change } = saved;
  const [value, setValue] = useState<CopySettings>({ copy_mode, repeat_minutes, next_copy_at, on_breaking_change });
  const save = useSaveCopySettings(connectionId);
  const happens = effect(saved, value, status);
  return (
    <Section
      variant="panel"
      title="How this connection copies"
      actions={canWrite && <Button size="sm" loading={save.isPending} disabled={sameSettings(saved, value) || !!copyProblem(value)} onClick={() => save.mutate(value)}>Save</Button>}
    >
      <fieldset disabled={!canWrite} className="space-y-4">
        <CopyFields value={value} onChange={setValue} notPossible={saved.not_possible} sourceType={sourceType} />
        {happens && <InlineAlert tone="warning">{happens}</InlineAlert>}
        {save.isError && <InlineAlert tone="error" title="Not saved">{formatApiDetail(save.error)}</InlineAlert>}
      </fieldset>
    </Section>
  );
}

function ColumnsLeftOut({ connectionId, tableNames }: { connectionId: string; tableNames: Map<string, string> }) {
  const { data } = useSavedChoices(connectionId);
  const chosen = (data ?? []).filter((c) => c.columns !== null || Object.keys(c.renames).length > 0 || c.emptied.length > 0 || c.never_applied);
  if (chosen.length === 0) return null;
  return (
    <Section variant="panel" title="Chosen columns" description="Change them on the page Edit. A table with a changed choice is copied again.">
      <ul className="divide-y divide-border-subtle text-ui">
        {chosen.map((c) => (
          <li key={c.stream_id} className="space-y-1 py-2.5 first:pt-0 last:pb-0 [overflow-wrap:anywhere]">
            <p className="font-mono text-xs font-medium text-foreground">{tableNames.get(c.stream_id) ?? c.stream_id}</p>
            {c.never_applied ? (
              <p className="text-muted-foreground">An older version stored a choice but copied every column. Choose again to apply it.</p>
            ) : (
              <>
                {c.columns !== null && <p className="text-muted-foreground">Copies only <span className="font-mono text-xs">{c.columns.join(", ")}</span></p>}
                {Object.entries(c.renames).map(([from, to]) => <p key={from} className="font-mono text-xs text-muted-foreground">{from} → {to}</p>)}
                {c.emptied.length > 0 && <p className="text-muted-foreground">Copied earlier and empty now: <span className="font-mono text-xs">{c.emptied.join(", ")}</span></p>}
              </>
            )}
          </li>
        ))}
      </ul>
    </Section>
  );
}
