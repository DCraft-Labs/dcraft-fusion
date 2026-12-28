import { useState, type FormEvent } from "react";
import { useNavigate } from "react-router-dom";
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
import { useEmailReady, type Channel } from "./components/api";
import { buildChannelPayload, validateChannel, EMPTY_CHANNEL_FORM, type ChannelForm } from "./components/payloads";

const CHANNEL_TYPES = [
  { value: "slack", label: "Slack" },
  { value: "teams", label: "Microsoft Teams" },
  { value: "pagerduty", label: "PagerDuty" },
  { value: "email", label: "Email" },
  { value: "webhook", label: "Webhook" },
];

const WEBHOOK_PLACEHOLDER: Record<string, string> = {
  slack: "https://hooks.slack.com/services/…",
  teams: "https://….logic.azure.com/workflows/…",
  webhook: "https://hooks.example.com/alerts",
};

function FieldError({ id, message }: { id: string; message?: string }) {
  return message ? (
    <p id={id} className="text-xs text-destructive">
      {message}
    </p>
  ) : null;
}

export function CreateAlertChannelPage() {
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const [submitted, setSubmitted] = useState(false);
  const [form, setForm] = useState<ChannelForm>(EMPTY_CHANNEL_FORM);
  const set = (patch: Partial<ChannelForm>) => setForm((prev) => ({ ...prev, ...patch }));

  const createMutation = useMutation({
    mutationFn: () => api.post<Channel>("/alerts/channels", buildChannelPayload(form)).then((r) => r.data),
    onSuccess: (channel) => {
      queryClient.invalidateQueries({ queryKey: ["alerts", "channels"] });
      navigate(`/alerts/channels/${channel.channel_id}`);
    },
  });

  const emailReady = useEmailReady();

  const errors = submitted ? validateChannel(form) : {};
  const field = (id: string, key: string) => ({
    id,
    "aria-invalid": !!errors[key],
    "aria-describedby": errors[key] ? `${id}-error` : undefined,
  });

  const onSubmit = (e: FormEvent) => {
    e.preventDefault();
    setSubmitted(true);
    if (Object.keys(validateChannel(form)).length > 0) return;
    createMutation.mutate();
  };

  const usesUrl = form.type in WEBHOOK_PLACEHOLDER;

  return (
    <Page width="narrow">
      <PageHeader back={{ to: "/alerts/channels", label: "Channels" }} title="Create notification channel" />

      <form onSubmit={onSubmit} noValidate className="space-y-8">
        {createMutation.isError && (
          <InlineAlert tone="error" title="Couldn't create channel">
            {formatApiDetail(createMutation.error)}
          </InlineAlert>
        )}

        <Section title="Destination">
          <div className="space-y-4">
            <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
              <div className="space-y-1.5">
                <Label htmlFor="ch-name" required>Channel name</Label>
                <Input
                  {...field("ch-name", "name")}
                  value={form.name}
                  onChange={(e) => set({ name: e.target.value })}
                  placeholder="Ops Slack"
                  maxLength={255}
                  required
                />
                <FieldError id="ch-name-error" message={errors.name} />
              </div>

              <div className="space-y-1.5">
                <Label htmlFor="ch-type">Type</Label>
                <Select value={form.type} onValueChange={(v) => set({ type: v })}>
                  <SelectTrigger id="ch-type"><SelectValue /></SelectTrigger>
                  <SelectContent>
                    {CHANNEL_TYPES.map((t) => (
                      <SelectItem key={t.value} value={t.value}>{t.label}</SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>
            </div>

            {usesUrl && (
              <div className="space-y-1.5">
                <Label htmlFor="ch-webhook" required>Webhook URL</Label>
                <Input
                  {...field("ch-webhook", "webhook_url")}
                  type="url"
                  value={form.webhook_url}
                  onChange={(e) => set({ webhook_url: e.target.value })}
                  placeholder={WEBHOOK_PLACEHOLDER[form.type]}
                  required
                />
                <p className="text-xs text-muted-foreground">
                  Stored encrypted and not shown again. Addresses inside a private network are refused.
                </p>
                {form.type === "teams" && (
                  <p className="text-xs text-muted-foreground">
                    In Teams, open the channel's Workflows and add "Send webhook alerts to a channel". It shows this address once. The older
                    "Incoming Webhook" connector is switched off by Microsoft.
                  </p>
                )}
                <FieldError id="ch-webhook-error" message={errors.webhook_url} />
              </div>
            )}

            {form.type === "pagerduty" && (
              <div className="grid grid-cols-1 gap-4 sm:grid-cols-[minmax(0,1fr)_10rem]">
                <div className="space-y-1.5">
                  <Label htmlFor="ch-pd-key" required>Integration key</Label>
                  <Input
                    {...field("ch-pd-key", "integration_key")}
                    value={form.integration_key}
                    onChange={(e) => set({ integration_key: e.target.value })}
                    placeholder="32 letters and digits"
                    autoComplete="off"
                    required
                  />
                  <p className="text-xs text-muted-foreground">
                    Of an "Events API V2" integration on the PagerDuty service. Stored encrypted and not shown again. An incident opens with
                    the alert, and follows when somebody confirms or resolves the alert here.
                  </p>
                  <FieldError id="ch-pd-key-error" message={errors.integration_key} />
                </div>
                <div className="space-y-1.5">
                  <Label htmlFor="ch-pd-region">Service region</Label>
                  <Select value={form.region} onValueChange={(v) => set({ region: v })}>
                    <SelectTrigger id="ch-pd-region"><SelectValue /></SelectTrigger>
                    <SelectContent>
                      <SelectItem value="us">US</SelectItem>
                      <SelectItem value="eu">EU</SelectItem>
                    </SelectContent>
                  </Select>
                </div>
              </div>
            )}

            {form.type === "webhook" && (
              <div className="space-y-1.5">
                <Label htmlFor="ch-method">Method</Label>
                <Select value={form.webhook_method} onValueChange={(v) => set({ webhook_method: v })}>
                  <SelectTrigger id="ch-method"><SelectValue /></SelectTrigger>
                  <SelectContent>
                    {["POST", "PUT", "PATCH"].map((m) => (
                      <SelectItem key={m} value={m}>{m}</SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>
            )}

            {form.type === "email" && emailReady === false && (
              <InlineAlert tone="warning" title="This server cannot send email yet">
                An administrator has to set SMTP_HOST and SMTP_FROM on the control plane. Until then, messages to this channel fail.
              </InlineAlert>
            )}

            {form.type === "email" && (
              <div className="space-y-1.5">
                <Label htmlFor="ch-email" required>Recipients</Label>
                <Input
                  {...field("ch-email", "email_recipients")}
                  value={form.email_recipients}
                  onChange={(e) => set({ email_recipients: e.target.value })}
                  placeholder="ops@company.com, oncall@company.com"
                  required
                />
                <p className="text-xs text-muted-foreground">Separate multiple email addresses with commas.</p>
                <FieldError id="ch-email-error" message={errors.email_recipients} />
              </div>
            )}
          </div>
        </Section>

        <Section title="Rate limits" description="Messages over the limit wait until there is room again.">
          <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
            <div className="space-y-1.5">
              <Label htmlFor="ch-rate-hr" optional>Max per hour</Label>
              <Input
                {...field("ch-rate-hr", "rate_limit_per_hour")}
                type="number"
                min="1"
                value={form.rate_limit_per_hour}
                onChange={(e) => set({ rate_limit_per_hour: e.target.value })}
                placeholder="Unlimited"
              />
              <FieldError id="ch-rate-hr-error" message={errors.rate_limit_per_hour} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="ch-rate-day" optional>Max per day</Label>
              <Input
                {...field("ch-rate-day", "rate_limit_per_day")}
                type="number"
                min="1"
                value={form.rate_limit_per_day}
                onChange={(e) => set({ rate_limit_per_day: e.target.value })}
                placeholder="Unlimited"
              />
              <FieldError id="ch-rate-day-error" message={errors.rate_limit_per_day} />
            </div>
          </div>
        </Section>

        <WizardFooter
          start={
            <Button type="button" variant="outline" onClick={() => navigate("/alerts/channels")}>
              Cancel
            </Button>
          }
        >
          <Button type="submit" loading={createMutation.isPending}>
            Create channel
          </Button>
        </WizardFooter>
      </form>
    </Page>
  );
}
