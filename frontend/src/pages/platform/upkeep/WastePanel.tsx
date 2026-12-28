import { useState } from "react";
import { formatBytes, formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { MetricStrip } from "@/components/ui/metric-strip";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { useCan } from "../api";
import { cost, money, type UpkeepTableDetail, type WastePart } from "./api";
import { UpkeepOptionsDialog } from "./UpkeepOptionsDialog";

/** What a table's files cost and which of them nobody needs. Money only with the customer's own price. */
export function WastePanel({ table }: { table: UpkeepTableDetail }) {
  const canWrite = useCan("platform:write");
  const [editing, setEditing] = useState(false);
  const w = table.waste;
  const part = (id: string, label: string, p: WastePart, what: string) => ({
    id,
    label,
    value: p.bytes === null ? "Not known yet" : formatBytes(p.bytes),
    hint: [p.cost_month !== null && w ? `${cost(p.cost_month, w.currency)} a month` : undefined, p.files ? `${formatNumber(p.files)} files` : undefined, what]
      .filter(Boolean)
      .join(" · "),
  });
  return (
    <Section
      title="Storage"
      description={
        w ? (
          <>
            Counted <RelativeTime date={w.measured_at} />.{" "}
            {w.price_per_gb_month === null
              ? "No price is set, so there is no amount of money here."
              : `At ${money(w.price_per_gb_month, w.currency, 6)} per GB and month, the price you set.`}
          </>
        ) : (
          table.refused.waste ?? "The files were not counted yet. Automatic upkeep does it once a day, or start the job below."
        )
      }
      actions={canWrite && <Button size="sm" variant="outline" onClick={() => setEditing(true)}>Set price</Button>}
    >
      {w && (
        <>
          <MetricStrip
            aria-label="Where the storage goes"
            metrics={[
              part("current", "Current table", w.current, ""),
              part("old", "Old versions", w.old_versions, "until they are removed"),
              part("unused", "Unused files", w.unused, "older than 3 days"),
              part("small", "Small files", w.small_files, w.small_files.bytes === null ? "after the first merge" : w.small_files.bytes > 0 ? "saved by merging, estimated" : ""),
            ]}
          />
          {(w.waiting_bytes > 0 || w.other_bytes > 0) && (
            <p className="mt-2 text-xs text-muted-foreground">
              {[
                w.waiting_bytes > 0 && `${formatBytes(w.waiting_bytes)} belong to no version but are younger than 3 days, so they may still be in use`,
                w.other_bytes > 0 && `${formatBytes(w.other_bytes)} are files that no Iceberg writer makes. Upkeep leaves them alone`,
              ].filter(Boolean).join(". ")}.
            </p>
          )}
        </>
      )}
      {editing && <UpkeepOptionsDialog onClose={() => setEditing(false)} />}
    </Section>
  );
}
