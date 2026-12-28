import { formatApiDetail } from "@/lib/api-errors";
import { cn } from "@/lib/utils";
import { Badge } from "@/components/ui/badge";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Section } from "@/components/ui/section";
import { Skeleton } from "@/components/ui/skeleton";
import { formatCpuMillis, formatEta, formatMemoryMi, type AdmissionMode } from "./model";

interface AdmissionStepProps {
  modes: AdmissionMode[];
  loading: boolean;
  error: unknown;
  selectedMode: string;
  onSelect: (mode: string) => void;
  /** The capture worker loads the source, whatever is chosen here. */
  byCapture: boolean;
}

export function AdmissionStep({ modes, loading, error, selectedMode, onSelect, byCapture }: AdmissionStepProps) {
  return (
    <Section
      variant="panel"
      title="Admission mode"
      description={
        byCapture
          ? "The capture worker loads this source at its own speed. The choice here sizes only the older load workers and does not change that."
          : "Available initial-load speeds based on your selected tables and the cluster's resource pool."
      }
    >
      <div className="space-y-3">
        {loading ? (
          <div className="space-y-2.5">
            <Skeleton className="h-16 w-full rounded-lg" />
            <Skeleton className="h-16 w-full rounded-lg" />
            <Skeleton className="h-16 w-full rounded-lg" />
          </div>
        ) : error != null ? (
          <InlineAlert tone="error" title="Could not check available capacity">
            {formatApiDetail(error)} Go back to Configuration and try again.
          </InlineAlert>
        ) : modes.length === 0 ? (
          <p className="py-6 text-center text-ui text-muted-foreground">
            No admission modes returned.
          </p>
        ) : (
          modes.map((m) => {
            const selected = selectedMode === m.mode;
            return (
              <label
                key={m.mode}
                className={cn(
                  "flex items-center justify-between gap-4 rounded-lg border p-4 transition-colors has-[:focus-visible]:ring-3 has-[:focus-visible]:ring-ring/40",
                  !m.fits
                    ? "cursor-not-allowed border-border bg-surface-1/50 opacity-55"
                    : selected
                      ? "cursor-pointer border-primary bg-primary/8"
                      : "cursor-pointer border-border hover:bg-surface-1",
                )}
              >
                <input
                  type="radio"
                  name="admission_mode"
                  value={m.mode}
                  checked={selected}
                  disabled={!m.fits}
                  onChange={() => onSelect(m.mode)}
                  className="sr-only"
                />
                <div className="min-w-0 flex-1">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="text-sm font-semibold capitalize text-foreground">
                      {m.mode}
                    </span>
                    {!m.fits && <Badge variant="secondary">Unavailable</Badge>}
                  </div>
                  <p className="mt-1 text-xs text-muted-foreground">
                    {formatCpuMillis(m.cpu_millis)} · {formatMemoryMi(m.memory_mi)}
                    {!m.fits && m.reason && (
                      <span className="text-destructive"> — {m.reason === "insufficient_capacity" ? "not enough free capacity" : m.reason}</span>
                    )}
                  </p>
                </div>
                <div className="shrink-0 text-right">
                  <div className="num text-sm font-semibold text-foreground">
                    {formatEta(m.eta_seconds)}
                  </div>
                  <div className="text-xs text-muted-foreground">ETA</div>
                </div>
              </label>
            );
          })
        )}
      </div>
    </Section>
  );
}
