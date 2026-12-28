import { useState } from "react";
import { useMutation } from "@tanstack/react-query";
import { Plug } from "lucide-react";
import { api } from "@/lib/api";
import { Button } from "@/components/ui/button";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Section } from "@/components/ui/section";
import { FormField } from "@/pages/connectors/components/FormField";
import { TestOutcome } from "@/pages/connectors/components/TestOutcome";
import { AbilityBadge } from "./AbilityBadge";
import type { CheckResult } from "./api";
import { SettingsFields } from "./SettingsFields";
import type { SystemForm } from "./settings";

/** What to prepare, the name, all settings, and a try-out that saves nothing. `savedId` lets it use the saved secrets. */
export function SystemFormFields({ form, savedId }: { form: SystemForm; savedId?: string }) {
  const { connector } = form;
  const subject = connector.category === "source" ? "Source" : "Destination";
  const current = JSON.stringify(form.values);
  const [checked, setChecked] = useState<string | null>(null);
  const check = useMutation({
    mutationFn: () =>
      api
        .post<CheckResult>("/connect/check", {
          id: savedId,
          category: connector.category,
          connector_type: connector.connector_type,
          settings: form.settings,
        })
        .then((r) => r.data),
    onMutate: () => setChecked(current),
  });

  return (
    <div className="space-y-6">
      {connector.needs && (
        <InlineAlert title="Prepare this first">
          <p className="max-w-[80ch] whitespace-pre-line">{connector.needs}</p>
        </InlineAlert>
      )}

      <Section variant="panel" title="Settings" actions={<AbilityBadge connector={connector} />}>
        <div className="space-y-4">
          <FormField label={`${subject} name`} required error={form.tried ? form.nameError : undefined}>
            {({ id, ...a11y }) => (
              <Input id={id} {...a11y} maxLength={255} value={form.name} onChange={(e) => form.setName(e.target.value)} />
            )}
          </FormField>
          <SettingsFields form={form} />
        </div>
      </Section>

      <Section variant="panel" title="Try the settings" description="Connects once with what is in the form. Nothing is saved.">
        <div className="space-y-4">
          {checked === current && (check.data || check.error) && (
            <TestOutcome subject={subject} data={check.data} error={check.error} />
          )}
          <Button
            type="button"
            variant="outline"
            onClick={() => (Object.keys(form.errors).length === 0 ? check.mutate() : form.attempt())}
            loading={check.isPending}
          >
            <Plug />
            Try settings
          </Button>
        </div>
      </Section>
    </div>
  );
}
