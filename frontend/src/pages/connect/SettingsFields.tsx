import { Fragment, useState } from "react";
import { ChevronRight } from "lucide-react";
import { Button } from "@/components/ui/button";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { Textarea } from "@/components/ui/textarea";
import { FieldGrid, FormField } from "@/pages/connectors/components/FormField";
import type { ConnectField } from "./api";
import { HostKeyField } from "@/pages/connectors/components/HostKeyField";
import { HIDDEN, serverOf, splitFields, type SystemForm } from "./settings";

const NOTHING = "__nothing__";

/** Every setting of a system, drawn from the server's description of it. */
export function SettingsFields({ form }: { form: SystemForm }) {
  const { shown, movedField, askAgain } = form;
  const warning = movedField && askAgain.length > 0 && (
    <InlineAlert tone="warning" title="The address, or how it is checked, changed" className="sm:col-span-2">
      Saved secrets are never sent to a new address, or to one that is checked differently. Enter again before you save: {askAgain.map((f) => f.label).join(", ")}.
    </InlineAlert>
  );
  const [opened, setOpened] = useState(false);
  const { main, more } = splitFields(shown, form.connector.fields.length, form.stored);
  // Never hide a field that has something to say.
  const open = opened || more.some((f) => f === movedField || askAgain.includes(f) || (form.tried && form.errors[f.key]));
  const draw = (fields: ConnectField[]) =>
    fields.map((field) => (
      <Fragment key={field.key}>
        <SettingField field={field} form={form} />
        {field === movedField && warning}
      </Fragment>
    ));
  return (
    <div className="space-y-4">
      <FieldGrid>
        {movedField && !shown.includes(movedField) && warning}
        {draw(main)}
      </FieldGrid>
      {more.length > 0 && (
        <>
          <Button type="button" variant="ghost" size="sm" aria-expanded={open} onClick={() => setOpened(!open)}>
            <ChevronRight className={open ? "rotate-90" : undefined} />
            More settings ({more.length})
          </Button>
          {open && <FieldGrid>{draw(more)}</FieldGrid>}
        </>
      )}
    </div>
  );
}

function SettingField({ field, form }: { field: ConnectField; form: SystemForm }) {
  const value = form.values[field.key];
  const set = (next: string | boolean | null) => form.setValue(field.key, next);
  const again = form.askAgain.includes(field);
  const removed = form.isRemoved(field);
  const keeps = form.isSaved(field) && !again && !removed;
  const hint = [field.help, keeps ? "Saved. Leave it empty to keep it." : removed ? "Removed when you save." : ""].filter(Boolean).join(" ") || undefined;
  const wide = ["long_text", "switch", "host_key"].includes(field.kind);

  return (
    <FormField
      label={field.label}
      required={(field.required && field.kind !== "switch" && !keeps) || again}
      hint={hint}
      error={form.tried ? form.errors[field.key] : undefined}
      className={wide ? "sm:col-span-2" : undefined}
    >
      {({ id, ...a11y }) => {
        if (field.kind === "switch") {
          return <Switch id={id} {...a11y} className="mt-0.5 block" checked={value === true} onCheckedChange={set} />;
        }
        const text = String(value ?? "");
        if (field.kind === "host_key") {
          const { host, port } = serverOf(field);
          return (
            <div id={id} {...a11y} tabIndex={-1}>
              <HostKeyField host={String(form.values[host] ?? "")} port={String(form.values[port] ?? "")} value={text} onConfirm={set} />
            </div>
          );
        }
        if (field.kind === "choice") {
          return (
            <Select value={text} onValueChange={(v) => set(v === NOTHING ? "" : v)}>
              <SelectTrigger id={id} {...a11y}>
                <SelectValue placeholder="Choose" />
              </SelectTrigger>
              <SelectContent>
                {!field.required && (!field.default || field.choices.includes("")) && <SelectItem value={NOTHING}>Not set</SelectItem>}
                {field.choices.filter(Boolean).map((c) => (
                  <SelectItem key={c} value={c}>
                    {c}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          );
        }
        const common = {
          id,
          ...a11y,
          value: text,
          placeholder: keeps ? HIDDEN : undefined,
          spellCheck: false,
          autoComplete: field.secret ? "new-password" : "off",
        };
        const control =
          field.kind === "long_text" ? (
            <Textarea {...common} className="min-h-28 font-mono text-xs" onChange={(e) => set(e.target.value)} />
          ) : (
            <Input
              {...common}
              className="font-mono"
              type={field.secret ? "password" : "text"}
              inputMode={field.kind === "number" ? "decimal" : undefined}
              onChange={(e) => set(e.target.value)}
            />
          );
        if (!form.isSaved(field) || field.required) return control;
        return (
          <div className="flex items-start gap-2">
            <div className="min-w-0 flex-1">{control}</div>
            <Button type="button" variant="outline" onClick={() => set(removed ? "" : null)}>
              {removed ? "Keep" : "Remove"}
              <span className="sr-only"> {field.label}</span>
            </Button>
          </div>
        );
      }}
    </FormField>
  );
}
