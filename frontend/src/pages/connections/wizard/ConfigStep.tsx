import { formatApiDetail } from "@/lib/api-errors";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Section } from "@/components/ui/section";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { CopyFields } from "@/pages/platform/capture/CopyFields";
import type { CopySettings, CopyWay } from "@/pages/platform/capture/api";
import type { WizardConfig } from "./model";

interface ConfigStepProps {
  config: WizardConfig;
  onChange: (config: WizardConfig) => void;
  copy: CopySettings;
  onCopy: (copy: CopySettings) => void;
  /** Ways of copying that these two cannot do, and why. */
  notPossible?: Partial<Record<CopyWay, string>>;
  sourceType?: string;
  /** The lake writer and the other destinations have different settings. */
  toIceberg: boolean;
  /** The first load is not done by the worker that these options belong to. */
  loadsItself: boolean;
  /** Written by the connect service, which has none of these options. */
  writesItself: boolean;
  /** The capture worker loads and follows the source. */
  byCapture: boolean;
  error: unknown;
}

export function ConfigStep({ config, onChange, copy, onCopy, notPossible, sourceType, toIceberg, loadsItself, writesItself, byCapture, error }: ConfigStepProps) {
  return (
    <Section variant="panel" title="Connection settings">
      <div className="space-y-5">
        {error != null && (
          <InlineAlert tone="error" title="Could not save the draft connection">
            {formatApiDetail(error)}
          </InlineAlert>
        )}

        <div className="space-y-1.5">
          <Label htmlFor="conn-name" required>
            Connection name
          </Label>
          <Input
            id="conn-name"
            value={config.name}
            onChange={(e) => onChange({ ...config, name: e.target.value })}
            placeholder="orders-mongo-to-iceberg"
          />
        </div>

        <div className="border-t border-border-subtle pt-5">
          <CopyFields value={copy} onChange={onCopy} notPossible={notPossible} sourceType={sourceType} />
        </div>

        {!writesItself && (
          <details className="rounded-lg border border-border-subtle bg-surface-1/50">
            <summary className="cursor-pointer select-none px-4 py-3 text-ui font-medium text-foreground">
              Advanced options
            </summary>
            <div className="grid grid-cols-1 gap-4 border-t border-border-subtle p-4 sm:grid-cols-2">
              {byCapture && (
                <InlineAlert tone="info" className="sm:col-span-2">
                  The capture worker loads and follows this source. The options here belong to the older workers and change nothing.
                </InlineAlert>
              )}
              {!loadsItself && (
                <>
                  <div className="space-y-1.5">
                    <Label htmlFor="parallelism">Initial-load parallelism (1–16)</Label>
                    <Input
                      id="parallelism"
                      type="number"
                      min={1}
                      max={16}
                      value={config.parallelism}
                      onChange={(e) => onChange({ ...config, parallelism: e.target.value })}
                      placeholder="4"
                    />
                  </div>
                  <div className="space-y-1.5">
                    <Label htmlFor="bulk-mode">Initial-load fetch engine</Label>
                    <Select
                      value={config.bulk_mode}
                      onValueChange={(v) => onChange({ ...config, bulk_mode: v })}
                    >
                      <SelectTrigger id="bulk-mode">
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectItem value="auto">Auto (recommended)</SelectItem>
                        <SelectItem value="duckdb">DuckDB (larger tables)</SelectItem>
                        <SelectItem value="python">Python (smaller tables)</SelectItem>
                      </SelectContent>
                    </Select>
                  </div>

                </>
              )}

              {!toIceberg && (
                <>
                  <div className="space-y-1.5 sm:col-span-2">
                    <Label htmlFor="cdc-batch">How changes are processed</Label>
                    <Select
                      value={config.cdc_batch_mode}
                      onValueChange={(v) => onChange({ ...config, cdc_batch_mode: v })}
                    >
                      <SelectTrigger id="cdc-batch">
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectItem value="per_event">Per event (lowest latency)</SelectItem>
                        <SelectItem value="per_batch">Per batch (higher throughput)</SelectItem>
                      </SelectContent>
                    </Select>
                  </div>

                  {config.cdc_batch_mode === "per_batch" && (
                    <>
                      <div className="space-y-1.5">
                        <Label htmlFor="batch-events">Max events per batch</Label>
                        <Input
                          id="batch-events"
                          type="number"
                          min={1}
                          value={config.cdc_batch_max_events}
                          onChange={(e) =>
                            onChange({ ...config, cdc_batch_max_events: e.target.value })
                          }
                          placeholder="500"
                        />
                      </div>
                      <div className="space-y-1.5">
                        <Label htmlFor="batch-wait">Max wait (minutes)</Label>
                        <Input
                          id="batch-wait"
                          type="number"
                          min={0.1}
                          step={0.1}
                          value={config.cdc_batch_max_wait_minutes}
                          onChange={(e) =>
                            onChange({ ...config, cdc_batch_max_wait_minutes: e.target.value })
                          }
                          placeholder="1"
                        />
                      </div>
                      <p className="text-xs text-muted-foreground sm:col-span-2">
                        Commits when either threshold is reached first. Multiple changes to the same row in a batch are compacted.
                      </p>
                    </>
                  )}
                </>
              )}

              {toIceberg && (
                <>
                  <div className="space-y-1.5">
                    <Label htmlFor="committer-mode">Iceberg write path</Label>
                    <Select
                      value={config.committer_mode}
                      onValueChange={(v) => onChange({ ...config, committer_mode: v })}
                    >
                      <SelectTrigger id="committer-mode">
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectItem value="staged">Staged (single committer)</SelectItem>
                        <SelectItem value="direct">Direct (worker writes)</SelectItem>
                      </SelectContent>
                    </Select>
                  </div>
                  <div className="space-y-1.5">
                    <Label htmlFor="drain-batch" optional>
                      Committer drain batch
                    </Label>
                    <Input
                      id="drain-batch"
                      type="number"
                      min={1}
                      value={config.drain_batch}
                      onChange={(e) => onChange({ ...config, drain_batch: e.target.value })}
                      placeholder="Cluster default"
                    />
                  </div>
                </>
              )}
            </div>
          </details>
        )}
      </div>
    </Section>
  );
}
