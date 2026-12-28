import { cn } from "@/lib/utils";
import { Input } from "@/components/ui/input";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { FieldGrid, FormField } from "@/pages/connectors/components/FormField";
import { ListField } from "../components/ListField";
import { MASK_LABEL, TAGS, TAG_LABEL } from "../labels";
import type { MaskType, Tag } from "../types";
import { LIMITS, type FormErrors, type PolicyForm } from "./form";

interface RuleFieldsProps {
  form: PolicyForm;
  errors: FormErrors;
  change: (change: Partial<PolicyForm>) => void;
}

const ACCESS_EFFECTS = [
  ["mask", "Mask columns"],
  ["filter", "Show only some rows"],
  ["deny", "Block"],
  ["allow", "Allow list for agents"],
] as const;
const RESIDENCY_EFFECTS = [["deny", "Block"], ["mask", "Mask for readers elsewhere"]] as const;

function TagPicker({ tags, onChange, legend, hint, error }: { tags: Tag[]; onChange: (tags: Tag[]) => void; legend: string; hint: string; error?: string }) {
  const offered = TAGS.filter((t) => t !== "none" || tags.includes(t));
  return (
    <fieldset className="space-y-1.5">
      <legend className="text-ui font-medium">{legend}</legend>
      <div className="flex flex-wrap gap-2">
        {offered.map((tag) => {
          const checked = tags.includes(tag);
          return (
            <label key={tag} className={cn("flex cursor-pointer items-center gap-2 rounded-md border px-3 py-2 text-ui", checked ? "border-primary bg-primary/12" : "border-border-strong bg-surface-1")}>
              <input type="checkbox" className="accent-primary" checked={checked} onChange={() => onChange(checked ? tags.filter((t) => t !== tag) : [...tags, tag])} />
              {TAG_LABEL[tag]}
            </label>
          );
        })}
      </div>
      {error && <p role="alert" className="text-xs text-destructive">{error}</p>}
      <p className="text-xs text-muted-foreground">{hint}</p>
    </fieldset>
  );
}

function Option({ id, label, hint, checked, onChange, error }: { id: string; label: string; hint: string; checked: boolean; onChange: (on: boolean) => void; error?: string }) {
  return (
    <div className="flex items-start gap-3">
      <Switch id={`rule-${id}`} checked={checked} onCheckedChange={onChange} aria-describedby={`rule-${id}-hint`} />
      <div className="space-y-0.5">
        <Label htmlFor={`rule-${id}`}>{label}</Label>
        {error && <p role="alert" className="text-xs text-destructive">{error}</p>}
        <p id={`rule-${id}-hint`} className="text-xs text-muted-foreground">{hint}</p>
      </div>
    </div>
  );
}

function CostFields({ form, errors, change }: RuleFieldsProps) {
  return (
    <div className="space-y-4">
      {errors.rule && <InlineAlert tone="error">{errors.rule}</InlineAlert>}
      <FieldGrid>
        {LIMITS.map((l) => (
          <FormField key={l.key} label={l.label} optional hint={"hint" in l ? l.hint : undefined} error={errors[l.key]}>
            {(control) => <Input {...control} inputMode="decimal" value={form.limits[l.key]} onChange={(e) => change({ limits: { ...form.limits, [l.key]: e.target.value } })} />}
          </FormField>
        ))}
        <FormField label="Most runs of the same query" optional error={errors.repeats} hint="By one person or agent. Queries that differ only in their values count as the same. Each copy of the policy service counts for itself.">
          {(control) => <Input {...control} inputMode="numeric" value={form.repeats} onChange={(e) => change({ repeats: e.target.value })} />}
        </FormField>
        <FormField label="Within minutes" error={errors.repeatMinutes}>
          {(control) => <Input {...control} inputMode="numeric" value={form.repeatMinutes} disabled={!form.repeats.trim()} onChange={(e) => change({ repeatMinutes: e.target.value })} />}
        </FormField>
      </FieldGrid>
      <Option
        id="shared"
        label="One budget for all of them together"
        hint="Without it, each person or agent has the budget for themselves. When a shared budget is used up, nobody it covers can run more queries."
        checked={form.shared}
        onChange={(shared) => change({ shared })}
        error={errors.shared}
      />
      <Option
        id="unsure"
        label="Refuse when the size is not sure"
        hint="A query is then judged and charged by the most it could read. Without it, a query whose size cannot be estimated well is let through."
        checked={form.blockUnsure}
        onChange={(blockUnsure) => change({ blockUnsure })}
      />
    </div>
  );
}

function AccessFields({ form, errors, change }: RuleFieldsProps) {
  const allow = form.effect === "allow";
  return (
    <div className="space-y-4">
      <FieldGrid>
        <FormField label="What it does">
          {(control) => (
            <Select
              value={form.effect}
              onValueChange={(v) => change({ effect: v as PolicyForm["effect"], tags: v === "mask" ? (form.tags.length ? form.tags : ["personal"]) : [] })}
            >
              <SelectTrigger {...control}><SelectValue /></SelectTrigger>
              <SelectContent>{ACCESS_EFFECTS.map(([id, label]) => <SelectItem key={id} value={id}>{label}</SelectItem>)}</SelectContent>
            </Select>
          )}
        </FormField>
        {form.effect === "mask" && (
          <FormField label="Show instead">
            {(control) => (
              <Select value={form.maskType} onValueChange={(v) => change({ maskType: v as MaskType })}>
                <SelectTrigger {...control}><SelectValue /></SelectTrigger>
                <SelectContent>{Object.entries(MASK_LABEL).map(([id, label]) => <SelectItem key={id} value={id}>{label}</SelectItem>)}</SelectContent>
              </Select>
            )}
          </FormField>
        )}
        {form.effect === "filter" && (
          <FormField label="Show only rows where" required error={errors.rowFilter} hint="A condition in SQL, as after WHERE.">
            {(control) => <Input {...control} value={form.rowFilter} onChange={(e) => change({ rowFilter: e.target.value })} placeholder="country = 'DE'" spellCheck={false} className="font-mono" />}
          </FormField>
        )}
      </FieldGrid>
      {allow && (
        <InlineAlert tone="warning" title="This limits agents">
          An agent with an allow list can use only what its allow rules name together. For people it changes nothing.
        </InlineAlert>
      )}
      <TagPicker
        legend="Columns with these tags"
        tags={form.tags}
        onChange={(tags) => change({ tags })}
        error={errors.tags}
        hint={allow ? "None means every column. Columns nobody checked are not allowed by a tag." : "Columns nobody checked are treated as if they had the tag."}
      />
      <ListField
        label="Columns by name"
        optional
        value={form.columns}
        onChange={(columns) => change({ columns })}
        placeholder={"email\nphone*"}
        hint={form.effect === "mask" ? "One per line. A * at the end matches the rest." : "One per line. Without tags and names, the rule is about the whole table or tool."}
      />
    </div>
  );
}

function ResidencyFields({ form, errors, change }: RuleFieldsProps) {
  return (
    <div className="space-y-4">
      <FieldGrid>
        <ListField label="Allowed regions" required value={form.regions} onChange={(regions) => change({ regions })} error={errors.regions} placeholder={"area:eea\ncountry:gb\nus-east-1"} hint="One per line: a region, a start such as eu-*, country:de, area:eu, area:eea or area:adequate (countries with an EU adequacy decision). Put not: in front to exclude one. An unknown region counts as outside." />
        <FormField label="What it does" hint={form.effect === "mask" ? "An engine that runs outside is still blocked, because it reads the data before it can mask it." : undefined}>
          {(control) => (
            <Select value={form.effect === "mask" ? "mask" : "deny"} onValueChange={(v) => change({ effect: v as "mask" | "deny" })}>
              <SelectTrigger {...control}><SelectValue /></SelectTrigger>
              <SelectContent>{RESIDENCY_EFFECTS.map(([id, label]) => <SelectItem key={id} value={id}>{label}</SelectItem>)}</SelectContent>
            </Select>
          )}
        </FormField>
      </FieldGrid>
      <TagPicker legend="Columns with these tags" tags={form.tags} onChange={(tags) => change({ tags })} error={errors.tags} hint="Columns nobody checked are treated as if they had the tag." />
      <div className="flex items-start gap-3">
        <Switch id="pause-running" checked={form.pauseRunning} onCheckedChange={(pauseRunning) => change({ pauseRunning })} aria-describedby="pause-running-hint" />
        <div className="space-y-1">
          <Label htmlFor="pause-running">Pause running connections that break this rule</Label>
          <p id="pause-running-hint" className="text-xs text-muted-foreground">Only while the rule is enforced and covers everyone. Off: they go on, and you get an alert.</p>
        </div>
      </div>
    </div>
  );
}

export function RuleFields(props: RuleFieldsProps) {
  if (props.form.module === "cost") return <CostFields {...props} />;
  if (props.form.module === "access") return <AccessFields {...props} />;
  return <ResidencyFields {...props} />;
}
