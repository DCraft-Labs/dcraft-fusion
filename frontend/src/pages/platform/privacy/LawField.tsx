import { FormField } from "@/pages/connectors/components/FormField";
import { Pick } from "./FormDialog";
import { lawTime, useLaws } from "./api-more";

/** Which law a request was made under. Empty until something is chosen: then the default of the settings counts. */
export function LawField({ value, onChange }: { value: string; onChange: (law: string) => void }) {
  const laws = useLaws().data;
  const chosen = laws?.laws.find((l) => l.law === (value || laws.default_law));
  return (
    <FormField label="Law" hint={chosen ? `Due ${lawTime(chosen)} after the request. A lawyer must confirm this for you.` : undefined}>
      {(control) => (
        <Pick {...control} value={value || laws?.default_law || ""} onChange={onChange} options={(laws?.laws ?? []).map((l) => [l.law, `${l.name}, ${lawTime(l)}`])} />
      )}
    </FormField>
  );
}
