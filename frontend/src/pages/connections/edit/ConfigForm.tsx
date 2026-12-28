import { formatApiDetail } from "@/lib/api-errors";
import { Button } from "@/components/ui/button";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Section } from "@/components/ui/section";
import { WizardFooter } from "@/components/ui/wizard-footer";

interface ConfigValues {
  name: string;
  parallelism: string;
}

interface ConfigFormProps {
  form: ConfigValues;
  /** False when the connect service does the first load, which has no such option. */
  hasParallelism: boolean;
  onChange: (form: ConfigValues) => void;
  onSave: () => void;
  onCancel: () => void;
  saving: boolean;
  error: unknown;
}

export function ConfigForm({ form, hasParallelism, onChange, onSave, onCancel, saving, error }: ConfigFormProps) {
  return (
    <form
      onSubmit={(e) => {
        e.preventDefault();
        onSave();
      }}
      className="space-y-6"
    >
      <Section variant="panel" title="Connection settings">
        <div className="space-y-4">
          {error != null && (
            <InlineAlert tone="error" title="Could not save configuration">
              {formatApiDetail(error)}
            </InlineAlert>
          )}

          <div className="space-y-1.5">
            <Label htmlFor="edit-name" required>
              Connection name
            </Label>
            <Input
              id="edit-name"
              value={form.name}
              onChange={(e) => onChange({ ...form, name: e.target.value })}
              required
            />
          </div>
          {hasParallelism && (
            <div className="space-y-1.5">
              <Label htmlFor="edit-par">Initial-load parallelism (1–16)</Label>
              <Input
                id="edit-par"
                type="number"
                min={1}
                max={16}
                value={form.parallelism}
                onChange={(e) => onChange({ ...form, parallelism: e.target.value })}
                placeholder="4"
              />
              <p className="text-xs text-muted-foreground">
                How many parts of a table are copied at once during the first load.
              </p>
            </div>
          )}
        </div>
      </Section>

      <WizardFooter
        start={
          <Button type="button" variant="outline" onClick={onCancel}>
            Cancel
          </Button>
        }
      >
        <Button type="submit" loading={saving}>
          Save changes
        </Button>
      </WizardFooter>
    </form>
  );
}
