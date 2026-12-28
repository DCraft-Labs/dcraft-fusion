import { useState } from "react";
import { formatApiDetail } from "@/lib/api-errors";
import { formatBytes, formatDuration } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { ErrorState } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { KeyValue } from "@/components/ui/key-value";
import { Label } from "@/components/ui/label";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { Skeleton } from "@/components/ui/skeleton";
import { useCan } from "../api";
import { useReading, useSaveReading, type Reading } from "./api";

const GB = 1024 ** 3;

/** How the log of a source is kept, and how gently its tables are read. */
export function SourceReading({ sourceId }: { sourceId: string }) {
  const reading = useReading(sourceId);
  if (reading.isError && !reading.data) {
    return <ErrorState size="sm" title="Couldn't load how this source is read" error={reading.error} onRetry={() => reading.refetch()} />;
  }
  if (!reading.data) return <Skeleton className="h-48 w-full rounded-lg" />;
  return <ReadingForm key={JSON.stringify([reading.data.page_pause_ms, reading.data.slow_page_ms, reading.data.slot_limit_bytes, reading.data.spill_alert_bytes])} sourceId={sourceId} saved={reading.data} />;
}

/** The text of a number field as a number, null when empty, NaN when it is none. */
const numberIn = (text: string) => (text.trim() === "" ? null : Number(text));
const outside = (n: number | null, low: number, high: number) => n !== null && !(n >= low && n <= high);

function ReadingForm({ sourceId, saved }: { sourceId: string; saved: Reading }) {
  const canWrite = useCan("sources:update");
  const save = useSaveReading(sourceId);
  const [pause, setPause] = useState(String(saved.page_pause_ms));
  const [slow, setSlow] = useState(saved.slow_page_ms ? String(saved.slow_page_ms / 1000) : "");
  const [limit, setLimit] = useState(saved.slot_limit_bytes ? String(saved.slot_limit_bytes / GB) : "");
  const [spill, setSpill] = useState(saved.spill_alert_bytes ? String(saved.spill_alert_bytes / GB) : "");
  const [ms, seconds, gigabytes, spilled] = [numberIn(pause) ?? 0, numberIn(slow), numberIn(limit), numberIn(spill)];
  // PostgreSQL keeps its log until it was read, however long that takes.
  const untilRead = !saved.no_slot_limit;
  const problem = outside(ms, 0, 30_000) ? "The pause is between 0 and 30000 milliseconds."
    : outside(seconds, 0.05, 600) ? "A slow page takes between 0.05 and 600 seconds."
    : outside(gigabytes, 1, 1_000_000) ? "The limit is at least 1 GB."
    : outside(spilled, 0.001, 1_000_000) ? "The warning is at least 0.001 GB."
    : null;
  const next = {
    page_pause_ms: Math.round(ms),
    slow_page_ms: seconds === null ? null : Math.round(seconds * 1000),
    slot_limit_bytes: gigabytes === null ? null : Math.round(gigabytes * GB),
    spill_alert_bytes: spilled === null ? null : Math.round(spilled * GB),
  };
  const changed = next.page_pause_ms !== saved.page_pause_ms || next.slow_page_ms !== saved.slow_page_ms || next.slot_limit_bytes !== saved.slot_limit_bytes || next.spill_alert_bytes !== saved.spill_alert_bytes;

  return (
    <Section
      variant="panel"
      title="Reading this source"
      description={saved.log}
      actions={canWrite && <Button size="sm" loading={save.isPending} disabled={!changed || !!problem} onClick={() => save.mutate(next)}>Save</Button>}
    >
      <div className="space-y-5">
        {saved.given_up_at && (
          <InlineAlert tone="error" title="The place in the log was given up">
            The limit below was reached <RelativeTime date={saved.given_up_at} />, so the source could free its disk. The connections are paused. Resume them to copy every table again.
          </InlineAlert>
        )}
        <KeyValue
          columns={untilRead ? 2 : 3}
          items={[
            { label: "Read up to", value: saved.read_until ? <RelativeTime date={saved.read_until} /> : "Not reported" },
            ...(untilRead
              ? [{ label: "Log kept for this reader", value: formatBytes(saved.held_bytes, "Not measured yet") }]
              : [
                  { label: "Log kept for", value: saved.kept_seconds ? formatDuration(saved.kept_seconds) : "Not known" },
                  { label: "Time left before changes are lost", value: saved.left_seconds !== null ? formatDuration(saved.left_seconds) : "Not known" },
                ]),
          ]}
        />
        <fieldset disabled={!canWrite} className="grid gap-4 sm:grid-cols-2 lg:grid-cols-3">
          <div className="space-y-1.5">
            <Label htmlFor="page-pause">Pause after every page (ms)</Label>
            <Input id="page-pause" type="number" min={0} max={30000} value={pause} onChange={(e) => setPause(e.target.value)} />
            <p className="text-xs text-muted-foreground">While tables are copied in full. 0 means no pause.</p>
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="slow-page" optional>Wait when a page is slow (seconds)</Label>
            <Input id="slow-page" type="number" min={0.05} step="any" value={slow} onChange={(e) => setSlow(e.target.value)} placeholder="Off" />
            <p className="text-xs text-muted-foreground">A page that takes this long is a sign of a busy source. The worker then rests as long as the page took.</p>
          </div>
          {saved.no_slot_limit ? (
            <p className="self-center text-xs text-muted-foreground">{saved.no_slot_limit}</p>
          ) : (
            <div className="space-y-1.5">
              <Label htmlFor="slot-limit" optional>Give up when the log reaches (GB)</Label>
              <Input id="slot-limit" type="number" min={1} step="any" value={limit} onChange={(e) => setLimit(e.target.value)} placeholder="Never" />
              <p className="text-xs text-muted-foreground">Protects the disk of the source. The connections are then paused, and every table has to be copied again.</p>
            </div>
          )}
          {saved.can_warn_of_spill && (
            <div className="space-y-1.5">
              <Label htmlFor="spill-alert" optional>Warn about large transactions (GB)</Label>
              <Input id="spill-alert" type="number" min={0.001} step="any" value={spill} onChange={(e) => setSpill(e.target.value)} placeholder="Off" />
              <p className="text-xs text-muted-foreground">When the server writes this much to disk between two looks, because a transaction did not fit in its memory. PostgreSQL 14 or later.</p>
            </div>
          )}
        </fieldset>
        {problem && <p className="text-xs text-destructive">{problem}</p>}
        {save.isError && <InlineAlert tone="error" title="Not saved">{formatApiDetail(save.error)}</InlineAlert>}
      </div>
    </Section>
  );
}
