import { Zap } from "lucide-react";
import { formatApiDetail } from "@/lib/api-errors";
import { Badge } from "@/components/ui/badge";
import { FlowPath } from "@/components/ui/flow-path";
import { InlineAlert } from "@/components/ui/inline-alert";
import { KeyValue } from "@/components/ui/key-value";
import { Section } from "@/components/ui/section";
import { AbilityBadge } from "@/pages/connect/AbilityBadge";
import type { Connector } from "@/pages/connect/api";
import { copyWords } from "@/pages/platform/capture/copy-ways";
import type { CopySettings } from "@/pages/platform/capture/api";
import { countStreamTransforms } from "../components/transform-steps";
import { formatEta, getDestType, getSourceType, type AdmissionMode, type StreamConfig } from "./model";
import type { DestinationRecord, SourceRecord } from "@/lib/records";

interface ReviewStepProps {
  name: string;
  source?: SourceRecord;
  destination?: DestinationRecord;
  streams: StreamConfig[];
  copy: CopySettings;
  sourceConnector?: Connector;
  destConnector?: Connector;
  mode?: AdmissionMode;
  activateNow: boolean;
  onActivateNow: (activate: boolean) => void;
  activationError: unknown;
  /** Why the capacity that was free a moment ago could not be reserved. */
  capacityLost?: string;
}

export function ReviewStep(props: ReviewStepProps) {
  const { name, source, destination, streams, copy, sourceConnector, destConnector, mode, activateNow, onActivateNow, activationError, capacityLost } = props;
  const transforms = streams.reduce((sum, s) => sum + countStreamTransforms(s.columns), 0);

  return (
    <div className="space-y-6">
      <FlowPath
        size="large"
        transforms={transforms}
        source={{
          name: source?.source_name ?? "Source",
          type: getSourceType(source),
        }}
        destination={{
          name: destination?.destination_name ?? "Destination",
          type: getDestType(destination),
        }}
      />

      <Section variant="panel" title={name}>
        <div className="space-y-5">
          <KeyValue
            columns={2}
            items={[
              { label: "Tables", value: `${streams.length} ${streams.length === 1 ? "table" : "tables"}` },
              { label: "Copies", value: copyWords(copy) },
              { label: "On a breaking change", value: copy.on_breaking_change === "hold" ? "Waits until you decide" : "Goes on" },
              {
                label: "Admission mode",
                value: mode ? `${mode.mode} (ETA ${formatEta(mode.eta_seconds)})` : "—",
              },
              ...(sourceConnector ? [{ label: "Source", value: <AbilityBadge connector={sourceConnector} /> }] : []),
              ...(destConnector ? [{ label: "Destination", value: <AbilityBadge connector={destConnector} /> }] : []),
              ...(transforms > 0
                ? [{ label: "Transforms", value: `${transforms} steps` }]
                : []),
            ]}
          />

          {streams.length > 0 && (
            <div className="space-y-2 border-t border-border-subtle pt-4">
              <div className="type-label">Selected tables</div>
              <div className="space-y-1.5">
                {streams.map((s) => {
                  const tc = countStreamTransforms(s.columns);
                  return (
                    <div key={`${s.schema_name ?? ""}.${s.name}`} className="flex flex-wrap items-center gap-2 text-xs">
                      <Badge variant="mono" className="h-auto min-h-5 min-w-0 shrink whitespace-normal break-all py-0.5">
                        {s.schema_name ? `${s.schema_name}.` : ""}
                        {s.name}
                      </Badge>
                      <span className="min-w-0 break-all text-muted-foreground">→ {s.dest_table_name || s.name}</span>
                      {s.cursor_field && <span className="text-muted-foreground">cursor {s.cursor_field}</span>}
                      {tc > 0 && (
                        <Badge variant="default">
                          <Zap />
                          {tc}
                        </Badge>
                      )}
                    </div>
                  );
                })}
              </div>
            </div>
          )}

          <label className="flex cursor-pointer items-center gap-2 border-t border-border-subtle pt-4 text-ui text-foreground">
            <input
              type="checkbox"
              checked={activateNow}
              onChange={(e) => onActivateNow(e.target.checked)}
              className="size-4 rounded border-border-strong accent-primary"
            />
            Activate immediately after creation
          </label>

          {activationError != null && (
            <InlineAlert tone="error" title="Could not activate connection">
              {formatApiDetail(activationError)}
            </InlineAlert>
          )}
          {capacityLost && (
            <InlineAlert tone="error" title="Capacity no longer available">
              Another connection reserved this capacity ({capacityLost}). Go back to Admission to choose another mode.
            </InlineAlert>
          )}
        </div>
      </Section>
    </div>
  );
}
