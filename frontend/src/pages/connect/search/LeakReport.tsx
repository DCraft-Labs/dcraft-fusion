import type { ReactNode } from "react";
import { formatNumber } from "@/lib/utils";
import { InlineAlert } from "@/components/ui/inline-alert";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { StatusBadge } from "@/components/ui/status-badge";
import { count } from "@/pages/platform/labels";
import { kindsInWords, type Leaks, type OutsideStore, type Run } from "./api";

/** One question of the report. `unknown` says why there is no answer, which is not the same as nothing found. */
function Item({ title, found, unknown, children }: { title: string; found: { count: number; ids: string[] | null }; unknown?: string; children?: ReactNode }) {
  const ids = found.ids ?? [];
  return (
    <li className="space-y-1 py-3 first:pt-0 last:pb-0">
      <div className="flex flex-wrap items-center gap-2">
        <span className="text-ui font-medium">{title}</span>
        <StatusBadge size="sm" kind={unknown ? "lagging" : found.count > 0 ? "failed" : "healthy"} label={unknown ? "Not checked" : found.count > 0 ? count(found.count, "entry", "entries") : "None found"} />
      </div>
      {unknown ? <p className="text-ui text-muted-foreground">{unknown}</p> : children && found.count > 0 && <p className="text-ui text-muted-foreground">{children}</p>}
      {!unknown && ids.length > 0 && (
        <details>
          <summary className="cursor-pointer text-xs text-muted-foreground">Show {ids.length < found.count ? `the first ${formatNumber(ids.length)} IDs` : "the IDs"}</summary>
          <p className="mt-1 max-h-48 overflow-auto break-all font-mono text-xs">{ids.join(", ")}</p>
        </details>
      )}
    </li>
  );
}

export function LeakReport({ store, run }: { store: OutsideStore; run: Run<Leaks> }) {
  if (run.status !== "succeeded") return <InlineAlert tone="error" title={`The scan of ${store.name} did not finish`}>{run.error ?? "Start it again."}</InlineAlert>;
  const r = run.result as Leaks;
  const whole = r.looked >= r.total;
  const notCompared = !store.compare_id ? "Choose a collection to compare with, and scan again." : r.compared === 0 ? "No entry names a document that could be looked up." : undefined;
  return (
    <Section
      variant="panel"
      title={`Report on ${store.name}`}
      description={<>Scanned <RelativeTime date={run.finished_at} />. {whole ? `All ${count(r.looked, "entry", "entries")} looked at.` : `${formatNumber(r.looked)} of ${count(r.total, "entry", "entries")} looked at, ${r.random ? "picked at random" : "the first ones the store returned"}. There may be more in the rest.`}</>}
    >
      <ul className="divide-y divide-border-subtle">
        <Item title="Personal data in the text" found={r.personal} unknown={r.looked > 0 && r.no_text === r.looked ? "No entry has text in the fields you named." : undefined}>
          Entries with {kindsInWords(r.kinds)}
        </Item>
        <Item title="Entries without rights" found={r.no_rights} unknown={r.rights_checked ? undefined : "No field with rights was named."}>Whoever can search the store finds these.</Item>
        <Item title="Rights wider than at the source" found={r.wider} unknown={notCompared ?? (!r.rights_checked ? "No field with rights was named." : !r.same_names ? "This store names people and groups in another way than the source, so they cannot be compared." : undefined)}>
          Somebody may see them here who may not see them at the source.
        </Item>
        <Item title="The source document is gone" found={r.gone} unknown={notCompared} />
      </ul>
      <p className="mt-3 text-xs text-muted-foreground">
        Found are values with a fixed form, such as e-mail addresses, phone and card numbers. Names and postal addresses are not found.
        {r.no_text > 0 && ` ${count(r.no_text, "entry has", "entries have")} no text in the fields you named.`}
        {!notCompared && r.no_source > 0 && ` ${count(r.no_source, "entry names", "entries name")} no source document.`}
      </p>
    </Section>
  );
}
