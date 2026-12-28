import { useState, type FormEvent } from "react";
import { Link, useNavigate } from "react-router-dom";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Section } from "@/components/ui/section";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectTrigger, SelectValue, SelectContent, SelectItem } from "@/components/ui/select";
import { InlineAlert } from "@/components/ui/inline-alert";
import { WizardFooter } from "@/components/ui/wizard-footer";
import { cn } from "@/lib/utils";
import { CARD_FOCUS, METRICS, OPERATORS, SEVERITIES } from "./components/alert-options";
import { severityLabel } from "./components/alert-options";
import { QueryError } from "./components/QueryError";
import { RuleCheck } from "./components/RuleCheck";
import { useChannels, useLookup, type LookupKind } from "./components/api";
import { buildRulePayload, validateRule, EMPTY_RULE_FORM, type RuleForm } from "./components/payloads";

const SCOPES = [
  { value: "global", label: "All connections" },
  { value: "connection", label: "Specific connection" },
  { value: "source", label: "Specific source" },
  { value: "destination", label: "Specific destination" },
];

export function CreateAlertRulePage() {
  const navigate = useNavigate();
  const [submitted, setSubmitted] = useState(false);

  const queryClient = useQueryClient();
  const [form, setForm] = useState<RuleForm>(EMPTY_RULE_FORM);

  const channelsQuery = useChannels();
  const channels = channelsQuery.data ?? [];
  const scopeKind = form.scope_type === "global" ? "connection" : (form.scope_type as LookupKind);
  const scopeList = useLookup(scopeKind, form.scope_type !== "global");
  const scopeLabel = scopeKind[0].toUpperCase() + scopeKind.slice(1);

  const createMutation = useMutation({
    mutationFn: () => api.post("/alerts/rules", buildRulePayload(form)),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["alerts", "rules"] });
      navigate("/alerts/rules");
    },
  });

  const errors = submitted ? validateRule(form) : {};

  const onSubmit = (e: FormEvent) => {
    e.preventDefault();
    setSubmitted(true);
    if (Object.keys(validateRule(form)).length > 0) return;
    createMutation.mutate();
  };

  const toggleChannel = (channelId: string) =>
    setForm((prev) => ({
      ...prev,
      channels: prev.channels.includes(channelId)
        ? prev.channels.filter((c) => c !== channelId)
        : [...prev.channels, channelId],
    }));

  return (
    <Page width="narrow">
      <PageHeader back={{ to: "/alerts/rules", label: "Rules" }} title="Create alert rule" />

      <form onSubmit={onSubmit} noValidate className="space-y-8">
        {createMutation.isError && (
          <InlineAlert tone="error" title="Couldn't create rule">{formatApiDetail(createMutation.error)}</InlineAlert>
        )}

        <Section title="Identity">
          <div className="space-y-4">
            <div className="space-y-1.5">
              <Label htmlFor="rule-name" required>Rule name</Label>
              <Input
                id="rule-name"
                value={form.name}
                onChange={(e) => setForm({ ...form, name: e.target.value })}
                placeholder="Changes arrive late"
                aria-invalid={!!errors.name}
                required
              />
              {errors.name && <p className="text-xs text-destructive">{errors.name}</p>}
            </div>

            <div>
              <fieldset className="space-y-1.5">
                <legend className="text-ui font-medium text-foreground">Severity</legend>
                <div className="grid grid-cols-2 gap-1.5 sm:grid-cols-4">
                  {SEVERITIES.map((s) => {
                    const checked = form.severity === s;
                    return (
                      <label
                        key={s}
                        className={cn(
                          CARD_FOCUS,
                          "flex h-9 cursor-pointer items-center justify-center rounded-md border text-ui font-medium transition-colors",
                          checked
                            ? "border-primary bg-primary/12 text-foreground"
                            : "border-border-strong bg-surface-1 text-muted-foreground hover:text-foreground",
                        )}
                      >
                        <input
                          type="radio"
                          name="severity"
                          value={s}
                          checked={checked}
                          onChange={() => setForm({ ...form, severity: s })}
                          className="sr-only"
                        />
                        {severityLabel(s)}
                      </label>
                    );
                  })}
                </div>
              </fieldset>
            </div>
          </div>
        </Section>

        <Section title="Condition">
          <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
            <div className="space-y-1.5">
              <Label htmlFor="rule-metric">Metric</Label>
              <Select value={form.metric} onValueChange={(v) => setForm({ ...form, metric: v })}>
                <SelectTrigger id="rule-metric"><SelectValue /></SelectTrigger>
                <SelectContent>
                  {METRICS.map((m) => (
                    <SelectItem key={m.value} value={m.value}>{m.label}</SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>

            <div className="space-y-1.5">
              <Label htmlFor="rule-operator">Operator</Label>
              <Select value={form.operator} onValueChange={(v) => setForm({ ...form, operator: v })}>
                <SelectTrigger id="rule-operator"><SelectValue /></SelectTrigger>
                <SelectContent>
                  {OPERATORS.map((o) => (
                    <SelectItem key={o.value} value={o.value}>{o.label}</SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>

            <div className="space-y-1.5">
              <Label htmlFor="rule-threshold" required>Threshold</Label>
              <Input
                id="rule-threshold"
                type="number"
                step="any"
                value={form.threshold}
                onChange={(e) => setForm({ ...form, threshold: e.target.value })}
                placeholder="30"
                aria-invalid={!!errors.threshold}
                required
              />
              {errors.threshold && <p className="text-xs text-destructive">{errors.threshold}</p>}
            </div>

            <div className="space-y-1.5">
              <Label htmlFor="rule-duration">For at least (minutes)</Label>
              <Input
                id="rule-duration"
                type="number"
                min="1"
                max="1440"
                value={form.window_minutes}
                onChange={(e) => setForm({ ...form, window_minutes: e.target.value })}
                placeholder="5 (default)"
                aria-invalid={!!errors.window_minutes}
              />
              {errors.window_minutes && <p className="text-xs text-destructive">{errors.window_minutes}</p>}
            </div>
          </div>
          <RuleCheck form={form} />
        </Section>

        <Section title="Scope">
          <div className="space-y-4">
            <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
              {SCOPES.map((opt) => {
                const checked = form.scope_type === opt.value;
                return (
                  <label
                    key={opt.value}
                    className={cn(
                      CARD_FOCUS,
                      "flex min-w-0 cursor-pointer items-center gap-2.5 rounded-lg border px-3 py-2.5 text-ui transition-colors",
                      checked ? "border-primary bg-primary/12 text-foreground" : "border-border bg-card hover:bg-surface-1",
                    )}
                  >
                    <input
                      type="radio"
                      name="scope_type"
                      value={opt.value}
                      checked={checked}
                      onChange={() => setForm({ ...form, scope_type: opt.value, scope_id: "" })}
                      className="accent-primary"
                    />
                    <span>{opt.label}</span>
                  </label>
                );
              })}
            </div>

            {form.scope_type !== "global" && (
              <div className="space-y-1.5">
                <Label htmlFor="rule-scope-id" required>{scopeLabel}</Label>
                {scopeList.isError && (
                  <QueryError what={`${scopeKind}s`} error={scopeList.error} onRetry={() => scopeList.refetch()} />
                )}
                <Select value={form.scope_id} onValueChange={(v) => setForm({ ...form, scope_id: v })}>
                  <SelectTrigger id="rule-scope-id" aria-invalid={!!errors.scope_id}>
                    <SelectValue placeholder={scopeList.isLoading ? "Loading…" : `Select ${scopeKind}`} />
                  </SelectTrigger>
                  <SelectContent>
                    {scopeList.options.map((o) => (
                      <SelectItem key={o.id} value={o.id}>{o.name}</SelectItem>
                    ))}
                  </SelectContent>
                </Select>
                {errors.scope_id && <p className="text-xs text-destructive">{errors.scope_id}</p>}
              </div>
            )}
          </div>
        </Section>

        <Section title="Who gets told">
          {channelsQuery.isError && (
            <QueryError
              what="notification channels"
              error={channelsQuery.error}
              onRetry={() => channelsQuery.refetch()}
              stale={!!channelsQuery.data}
              className="mb-3"
            />
          )}
          <div className="mb-3 space-y-2">
            {[
              { value: true, label: "Every channel, also those added later" },
              { value: false, label: "Only the channels I pick" },
            ].map((opt) => (
              <label key={opt.label} className="flex min-w-0 cursor-pointer items-center gap-2.5 text-ui">
                <input
                  type="radio"
                  name="all_channels"
                  checked={form.all_channels === opt.value}
                  onChange={() => setForm({ ...form, all_channels: opt.value })}
                  className="accent-primary"
                />
                <span>{opt.label}</span>
              </label>
            ))}
          </div>
          {form.all_channels ? (
            channels.length === 0 && channelsQuery.data && (
              <p className="text-ui text-muted-foreground">There is no channel yet, so for now the alert is only shown here.</p>
            )
          ) : !channelsQuery.data ? (
            !channelsQuery.isError && <p className="text-ui text-muted-foreground">Loading channels…</p>
          ) : channels.length === 0 ? (
            <InlineAlert
              tone="neutral"
              title="No notification channels yet"
              action={
                <Button asChild size="sm" variant="outline">
                  <Link to="/alerts/channels/new">Create channel</Link>
                </Button>
              }
            >
              Create one for PagerDuty, Microsoft Teams, Slack, email or a webhook first.
            </InlineAlert>
          ) : (
            <fieldset className="grid grid-cols-1 gap-2 sm:grid-cols-2">
              <legend className="sr-only">Notification channels</legend>
              {channels.map((ch) => {
                const checked = form.channels.includes(ch.channel_id);
                return (
                  <label
                    key={ch.channel_id}
                    className={cn(
                      CARD_FOCUS,
                      "flex min-w-0 cursor-pointer items-center gap-2.5 rounded-lg border px-3 py-2.5 text-ui transition-colors",
                      checked ? "border-primary bg-primary/12" : "border-border bg-card hover:bg-surface-1",
                    )}
                  >
                    <input
                      type="checkbox"
                      checked={checked}
                      onChange={() => toggleChannel(ch.channel_id)}
                      className="accent-primary"
                    />
                    <span className="min-w-0 truncate font-medium">{ch.channel_name}</span>
                    <span className="ml-auto text-xs text-muted-foreground">{ch.channel_type}</span>
                  </label>
                );
              })}
            </fieldset>
          )}
          {errors.channels && <p className="mt-2 text-xs text-destructive">{errors.channels}</p>}
        </Section>

        <Section title="When it is over">
          <div className="space-y-4">
            <label className="flex min-w-0 cursor-pointer items-start gap-2.5 text-ui">
              <input
                type="checkbox"
                checked={form.auto_resolve}
                onChange={(e) => setForm({ ...form, auto_resolve: e.target.checked })}
                className="mt-0.5 accent-primary"
              />
              <span>Resolve the alert when the condition clears</span>
            </label>
            {form.auto_resolve && (
              <div className="space-y-1.5 sm:max-w-xs">
                <Label htmlFor="rule-autoresolve" optional>Clear for at least (minutes)</Label>
                <Input
                  id="rule-autoresolve"
                  type="number"
                  min="1"
                  value={form.auto_resolve_minutes}
                  onChange={(e) => setForm({ ...form, auto_resolve_minutes: e.target.value })}
                  placeholder="Right away"
                  aria-invalid={!!errors.auto_resolve_minutes}
                />
                {errors.auto_resolve_minutes && <p className="text-xs text-destructive">{errors.auto_resolve_minutes}</p>}
              </div>
            )}
          </div>
        </Section>

        <WizardFooter
          start={
            <Button type="button" variant="outline" onClick={() => navigate("/alerts/rules")}>
              Cancel
            </Button>
          }
        >
          <Button type="submit" loading={createMutation.isPending}>
            Create rule
          </Button>
        </WizardFooter>
      </form>
    </Page>
  );
}
