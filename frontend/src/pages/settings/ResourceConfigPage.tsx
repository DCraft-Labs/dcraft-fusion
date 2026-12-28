import { useState, type FormEvent } from "react";
import { useNavigate } from "react-router-dom";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { useUnsavedGuard } from "@/pages/connections/components/unsaved-guard";
import { useToast } from "@/hooks/use-toast";
import { useIsAdministrator } from "@/pages/settings/people/api";
import { useResourceConfig, DEFAULT_RESOURCE_CONFIG as DEFAULT_CONFIG, type ResourceConfig } from "@/hooks/use-resource-config";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Section } from "@/components/ui/section";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Skeleton } from "@/components/ui/skeleton";
import { StatusBadge } from "@/components/ui/status-badge";
import { ErrorState } from "@/components/ui/error-state";
import { WizardFooter } from "@/components/ui/wizard-footer";
import { cn } from "@/lib/utils";

const POOL_OPTIONS = [
  {
    value: "dedicated" as const,
    label: "Dedicated to Fusion CDC",
    hint: "Instances are reserved for capture workers and lake writers only.",
  },
  {
    value: "shared" as const,
    label: "Shared with other workloads",
    hint: "Instances also run other services; admission control sizes initial loads more conservatively.",
  },
];

function coresHint(millis: number | null): string | undefined {
  if (!millis || millis <= 0) return undefined;
  const cores = millis / 1000;
  return `${Number.isInteger(cores) ? cores : cores.toFixed(1)} ${cores === 1 ? "core" : "cores"}`;
}

function gibHint(mi: number | null): string | undefined {
  if (!mi || mi <= 0) return undefined;
  const gib = mi / 1024;
  return `${Number.isInteger(gib) ? gib : gib.toFixed(1)} GiB`;
}

export function ResourceConfigPage() {
  const { toast } = useToast();
  const queryClient = useQueryClient();
  const navigate = useNavigate();

  const { data: saved, isLoading, isError, error, isFetching, refetch } = useResourceConfig();
  const [form, setForm] = useState<ResourceConfig | null>(null);
  const [submitted, setSubmitted] = useState(false);

  const config = form ?? saved ?? DEFAULT_CONFIG;
  const set = <K extends keyof ResourceConfig>(field: K, value: ResourceConfig[K]) =>
    setForm((prev) => ({ ...(prev ?? config), [field]: value }));

  // Before first setup there is nothing to lose by leaving, and every page leads back here.
  const { bypass, dialog: leaveDialog } = useUnsavedGuard(form !== null && !!saved?.resource_configured);

  const saveMutation = useMutation({
    mutationFn: (payload: ResourceConfig) => api.put("/resource-config", payload),
    onSuccess: async () => {
      // Wait for the refetch: leaving with the old answer cached bounces straight back here.
      await queryClient.invalidateQueries({ queryKey: ["resource-config"] });
      setForm(null);
      setSubmitted(false);
      toast({
        title: "Resource configuration saved",
        description: "Admission control will use these limits for new connections.",
      });
      bypass(() => navigate("/dashboard"));
    },
    onError: (err) => {
      toast({
        title: "Couldn't save resource configuration",
        description: formatApiDetail(err),
        variant: "destructive",
      });
    },
  });

  const cpuMinErr = (config.total_cpu_min_millis ?? 0) <= 0 ? "Enter a positive millicore value." : undefined;
  const cpuMaxErr =
    (config.total_cpu_max_millis ?? 0) <= 0
      ? "Enter a positive millicore value."
      : (config.total_cpu_max_millis ?? 0) < (config.total_cpu_min_millis ?? 0)
        ? "Max CPU must be at least min CPU."
        : undefined;
  const memMinErr = (config.total_memory_min_mi ?? 0) <= 0 ? "Enter a positive MiB value." : undefined;
  const memMaxErr =
    (config.total_memory_max_mi ?? 0) <= 0
      ? "Enter a positive MiB value."
      : (config.total_memory_max_mi ?? 0) < (config.total_memory_min_mi ?? 0)
        ? "Max memory must be at least min memory."
        : undefined;
  const typeErr = (config.instance_type ?? "").trim() === "" ? "Enter an instance type." : undefined;
  const countErr = config.instance_count <= 0 ? "Enter at least 1 instance." : undefined;

  const problems = (
    [
      ["CPU minimum", cpuMinErr],
      ["CPU maximum", cpuMaxErr],
      ["memory minimum", memMinErr],
      ["memory maximum", memMaxErr],
      ["instance type", typeErr],
      ["instance count", countErr],
    ] as const
  ).filter(([, err]) => err);
  const administrator = useIsAdministrator();
  const isValid = problems.length === 0;
  const isDirty = form !== null;
  const needsSetup = !isLoading && !saved?.resource_configured;

  const onSubmit = (e: FormEvent) => {
    e.preventDefault();
    setSubmitted(true);
    if (!isValid) return;
    saveMutation.mutate(config);
  };

  if (!administrator) {
    return (
      <Page width="narrow">
        <PageHeader back={{ to: "/settings", label: "Settings" }} title="Resource config" />
        <InlineAlert tone="info" title="Only an administrator can see and change this">
          {needsSetup ? "It is not set up yet. Until then no speed can be chosen for a first load." : "It is set up. There is nothing you need to do."}
        </InlineAlert>
      </Page>
    );
  }

  // Without the saved config an empty form would look like first-time setup, and saving it
  // would overwrite what is there.
  if (isError && !saved) {
    return (
      <Page width="narrow">
        <PageHeader back={{ to: "/settings", label: "Settings" }} title="Resource config" />
        <ErrorState error={error} title="Couldn't load the resource configuration" onRetry={() => refetch()} retrying={isFetching} />
      </Page>
    );
  }

  return (
    <Page width="narrow">
      <PageHeader
        back={needsSetup ? undefined : { to: "/settings", label: "Settings" }}
        title="Resource config"
        description="Set the compute available to Fusion CDC so admission control picks a safe speed mode for each connection's initial load."
        meta={
          !isLoading ? (
            needsSetup ? (
              <StatusBadge kind="lagging" label="Setup required" />
            ) : (
              <StatusBadge kind="healthy" label="Configured" />
            )
          ) : undefined
        }
      />

      {needsSetup && (
        <InlineAlert tone="warning" title="One-time setup before continuing">
          Save your cluster's CPU, memory, and instance details to unlock the rest of the console. You can update these limits at any time.
        </InlineAlert>
      )}

      {isLoading ? (
        <div className="space-y-6">
          <Skeleton className="h-36 w-full" />
          <Skeleton className="h-44 w-full" />
        </div>
      ) : (
        <form onSubmit={onSubmit} noValidate className="space-y-8">
          {saveMutation.isError && (
            <InlineAlert tone="error" title="Couldn't save configuration">
              {formatApiDetail(saveMutation.error)}
            </InlineAlert>
          )}

          <Section
            title="Cluster capacity"
            description="Minimum and maximum CPU and memory Fusion CDC can draw on across all connections."
          >
            <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
              <div className="space-y-1.5">
                <Label htmlFor="rc-cpu-min" required>CPU minimum (millicores)</Label>
                <Input
                  id="rc-cpu-min"
                  type="number"
                  min={1}
                  value={config.total_cpu_min_millis ?? ""}
                  onChange={(e) => set("total_cpu_min_millis", e.target.value === "" ? null : Number(e.target.value))}
                  placeholder="2000"
                  aria-invalid={submitted && !!cpuMinErr}
                />
                {submitted && cpuMinErr ? (
                  <p className="text-xs text-destructive">{cpuMinErr}</p>
                ) : (
                  coresHint(config.total_cpu_min_millis) && (
                    <p className="num text-xs text-muted-foreground">{coresHint(config.total_cpu_min_millis)}</p>
                  )
                )}
              </div>

              <div className="space-y-1.5">
                <Label htmlFor="rc-cpu-max" required>CPU maximum (millicores)</Label>
                <Input
                  id="rc-cpu-max"
                  type="number"
                  min={1}
                  value={config.total_cpu_max_millis ?? ""}
                  onChange={(e) => set("total_cpu_max_millis", e.target.value === "" ? null : Number(e.target.value))}
                  placeholder="16000"
                  aria-invalid={(submitted || config.total_cpu_max_millis != null) && !!cpuMaxErr}
                />
                {(submitted || config.total_cpu_max_millis != null) && cpuMaxErr ? (
                  <p className="text-xs text-destructive">{cpuMaxErr}</p>
                ) : (
                  coresHint(config.total_cpu_max_millis) && (
                    <p className="num text-xs text-muted-foreground">{coresHint(config.total_cpu_max_millis)}</p>
                  )
                )}
              </div>

              <div className="space-y-1.5">
                <Label htmlFor="rc-mem-min" required>Memory minimum (MiB)</Label>
                <Input
                  id="rc-mem-min"
                  type="number"
                  min={1}
                  value={config.total_memory_min_mi ?? ""}
                  onChange={(e) => set("total_memory_min_mi", e.target.value === "" ? null : Number(e.target.value))}
                  placeholder="4096"
                  aria-invalid={submitted && !!memMinErr}
                />
                {submitted && memMinErr ? (
                  <p className="text-xs text-destructive">{memMinErr}</p>
                ) : (
                  gibHint(config.total_memory_min_mi) && (
                    <p className="num text-xs text-muted-foreground">{gibHint(config.total_memory_min_mi)}</p>
                  )
                )}
              </div>

              <div className="space-y-1.5">
                <Label htmlFor="rc-mem-max" required>Memory maximum (MiB)</Label>
                <Input
                  id="rc-mem-max"
                  type="number"
                  min={1}
                  value={config.total_memory_max_mi ?? ""}
                  onChange={(e) => set("total_memory_max_mi", e.target.value === "" ? null : Number(e.target.value))}
                  placeholder="65536"
                  aria-invalid={(submitted || config.total_memory_max_mi != null) && !!memMaxErr}
                />
                {(submitted || config.total_memory_max_mi != null) && memMaxErr ? (
                  <p className="text-xs text-destructive">{memMaxErr}</p>
                ) : (
                  gibHint(config.total_memory_max_mi) && (
                    <p className="num text-xs text-muted-foreground">{gibHint(config.total_memory_max_mi)}</p>
                  )
                )}
              </div>
            </div>
          </Section>

          <Section title="Compute pool" description="Instances running workers and committers, and whether they are shared.">
            <div className="space-y-5">
              <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
                <div className="space-y-1.5">
                  <Label htmlFor="rc-type" required>Instance type</Label>
                  <Input
                    id="rc-type"
                    value={config.instance_type ?? ""}
                    onChange={(e) => set("instance_type", e.target.value)}
                    placeholder="m5.2xlarge"
                    className="font-mono"
                    aria-invalid={submitted && !!typeErr}
                  />
                  {submitted && typeErr && <p className="text-xs text-destructive">{typeErr}</p>}
                </div>

                <div className="space-y-1.5">
                  <Label htmlFor="rc-count" required>Instance count</Label>
                  <Input
                    id="rc-count"
                    type="number"
                    min={1}
                    value={config.instance_count}
                    onChange={(e) => set("instance_count", Math.max(1, Number(e.target.value) || 1))}
                    aria-invalid={submitted && !!countErr}
                  />
                  {submitted && countErr && <p className="text-xs text-destructive">{countErr}</p>}
                </div>
              </div>

              <fieldset className="space-y-2">
                <legend className="text-ui font-medium text-foreground">Pool scope</legend>
                <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
                  {POOL_OPTIONS.map((opt) => {
                    const checked = config.pool_scope === opt.value;
                    return (
                      <label
                        key={opt.value}
                        className={cn(
                          "flex cursor-pointer items-start gap-3 rounded-lg border p-3.5 transition-colors",
                          checked ? "border-primary bg-primary/12" : "border-border bg-card hover:bg-surface-1",
                        )}
                      >
                        <input
                          type="radio"
                          name="pool_scope"
                          value={opt.value}
                          checked={checked}
                          onChange={() => set("pool_scope", opt.value)}
                          className="mt-1 accent-primary"
                        />
                        <span className="min-w-0">
                          <span className="block text-sm font-medium text-foreground">{opt.label}</span>
                          <span className="mt-0.5 block text-xs text-muted-foreground">{opt.hint}</span>
                        </span>
                      </label>
                    );
                  })}
                </div>
              </fieldset>
            </div>
          </Section>

          {!isValid && (
            <p id="rc-blocked" className="text-ui text-muted-foreground" aria-live="polite">
              To save, fill in or correct: {problems.map(([field]) => field).join(", ")}.
            </p>
          )}

          <WizardFooter
            meta={isDirty ? "Unsaved changes" : undefined}
            start={
              isDirty ? (
                <Button type="button" variant="outline" onClick={() => setForm(null)}>
                  Reset
                </Button>
              ) : undefined
            }
          >
            <Button type="submit" loading={saveMutation.isPending} disabled={!isValid} aria-describedby={isValid ? undefined : "rc-blocked"}>
              {needsSetup ? "Save and continue" : "Save configuration"}
            </Button>
          </WizardFooter>
        </form>
      )}
      {leaveDialog}
    </Page>
  );
}
