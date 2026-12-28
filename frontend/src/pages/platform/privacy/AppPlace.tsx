/** The applications of other vendors in which a person can be erased, and why some have no such way. */
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Switch } from "@/components/ui/switch";
import { FieldGrid, FormField } from "@/pages/connectors/components/FormField";
import type { AppWay } from "./api-more";
import { LOGIN, type AppSettings } from "./app-places";

export function AppLogin({ way, settings, hasLogin, secret, onSecret, onChange }: { way: AppWay; settings: AppSettings; hasLogin: boolean; secret: string; onSecret: (s: string) => void; onChange: (s: AppSettings) => void }) {
  return (
    <>
      <FieldGrid>
        {LOGIN[way].fields.map(([key, label, placeholder]) => (
          <FormField key={key} label={label} required>
            {(control) => <Input {...control} autoComplete="off" placeholder={placeholder} value={String(settings[key] ?? "")} onChange={(e) => onChange({ ...settings, [key]: e.target.value })} />}
          </FormField>
        ))}
        <FormField label={LOGIN[way].secret} required={!hasLogin} hint={hasLogin ? "Leave empty to keep the stored one." : "One made for erasing, not the one a source reads with."}>
          {(control) => <Input {...control} type="password" autoComplete="new-password" value={secret} onChange={(e) => onSecret(e.target.value)} />}
        </FormField>
      </FieldGrid>
      {way === "stripe" && (
        <label className="flex items-center gap-2 text-ui">
          <Switch checked={!!settings.redaction} onCheckedChange={(redaction) => onChange({ ...settings, redaction })} />
          Also run Stripe's redaction job (a preview that Stripe has to switch on for your account)
        </label>
      )}
    </>
  );
}

export function NoWay() {
  return (
    <InlineAlert tone="info">
      Notion, SAP and NetSuite have no automatic way here. Notion's API can only move a page to the bin. SAP blocks and destroys personal data with its own tools, and NetSuite
      removes it in its own screens or by SuiteScript. Keep "Ask the person responsible" for them.
    </InlineAlert>
  );
}
