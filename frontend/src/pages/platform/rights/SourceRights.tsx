import { loadFailed } from "@/lib/query-client";
import { formatNumber } from "@/lib/utils";
import { ErrorState } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { KeyValue } from "@/components/ui/key-value";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { DirectoryUse } from "./DirectoryUse";
import { DIRECTORY_TYPES, duration, useSourceRights, type RightsPart } from "./api";

/** What the text states of the connect service mean, in the order they are shown. */
const TEXTS: [string, string][] = [
  ["no_text_found", "No text found (scans, pictures and silent recordings)"],
  ["service_failed", "Waiting for the service for pictures or speech"],
  ["partly", "Some of it could not be read"],
  ["cut", "Longer than the limit, cut off"],
  ["too_large", "Too large to read"],
  ["unsupported", "Format cannot be read"],
  ["failed", "Damaged, protected or not given"],
  ["waiting", "Still to be read"],
];

/** Much later than usual: the reading has stopped, or is far behind. */
const late = (p: RightsPart) => p.age_seconds > Math.max(300, 3 * p.worst_seconds);

/** For a source of the connect service: how fast rights arrive, and files whose text is missing. */
export function SourceRights({ id, type }: { id: string; type: string }) {
  const query = useSourceRights(id);
  const info = query.data;
  if (loadFailed(query)) {
    return <ErrorState size="sm" title="Couldn't load how fast rights arrive" error={query.error} onRetry={() => query.refetch()} />;
  }
  if (!info) return null;
  const files = info.texts.files ?? 0;
  const missing = TEXTS.filter(([key]) => info.texts[key] > 0);
  const stopped = info.parts.filter(late);

  return (
    <>
      {DIRECTORY_TYPES.includes(type.toLowerCase()) && <DirectoryUse id={id} />}

      {(info.vendor || info.parts.length > 0) && (
        <Section
          variant="panel"
          title="How fast rights arrive"
          description="The time from a change at the source, such as a removed right, until it is on its way to the destinations."
        >
          <div className="space-y-4">
            {stopped.length > 0 && (
              <InlineAlert tone="warning" title="Rights are older than usual">
                {stopped.map((p) => `${p.label}: last read ${duration(p.age_seconds)} ago.`).join(" ")} Until they are read again,
                people may still find what they may no longer see.
              </InlineAlert>
            )}
            {info.parts.length > 0 ? (
              <KeyValue
                columns={2}
                items={info.parts.map((p) => ({
                  label: p.label,
                  value: `${duration(p.worst_seconds)} at most in the last hour`,
                  hint: (
                    <>
                      Measured over {formatNumber(p.rounds)} reading{p.rounds === 1 ? "" : "s"}. Complete up to <RelativeTime date={p.as_of} refreshMs={5000} />.
                    </>
                  ),
                }))}
              />
            ) : (
              <p className="text-ui text-muted-foreground">
                Nothing measured yet. It starts when an active connection copies the tables with rights, such as access and principals.
              </p>
            )}
            {info.folders_waiting > 0 && (
              <p className="text-ui">
                {formatNumber(info.folders_waiting)} changed folder{info.folders_waiting === 1 ? "" : "s"}: the new rights are still being
                brought to the files inside.
              </p>
            )}
            {info.vendor && (
              <p className="max-w-[80ch] text-ui text-muted-foreground">
                What the vendor adds is not in these numbers. {info.vendor.note}{" "}
                <a className="underline underline-offset-2" href={info.vendor.link} target="_blank" rel="noreferrer">
                  Source
                </a>
              </p>
            )}
          </div>
        </Section>
      )}

      {(files > 0 || missing.length > 0) && (
        <Section
          variant="panel"
          title="Files without their full text"
          description="An AI search cannot find what is written in them. The columns text_state and text_note of the table files say why, for each file."
        >
          {missing.length > 0 ? (
            <KeyValue columns={3} items={missing.map(([key, label]) => ({ label, value: files ? `${formatNumber(info.texts[key])} of ${formatNumber(files)}` : formatNumber(info.texts[key]) }))} />
          ) : (
            <p className="text-ui text-muted-foreground">The text of all {formatNumber(files)} files was read.</p>
          )}
        </Section>
      )}
    </>
  );
}
