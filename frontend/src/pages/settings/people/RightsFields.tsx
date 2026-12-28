import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { FormField } from "@/pages/connectors/components/FormField";
import { customerName, useCustomers, useRoles } from "./api";

export interface Rights {
  is_superuser: boolean;
  bank_id: string | null;
  /** Belongs to no customer but to the installation: a company that uses it for itself. */
  of_installation: boolean;
  roles: string[];
}

const NONE = "none";
const OWN = "installation";

/** Administrator or not, and for everybody else the customer and the roles. */
export function RightsFields({ value, onChange, own }: { value: Rights; onChange: (rights: Rights) => void; own?: boolean }) {
  const customers = useCustomers();
  const roles = useRoles();
  const toggle = (name: string, on: boolean) =>
    onChange({ ...value, roles: on ? [...value.roles, name] : value.roles.filter((r) => r !== name) });

  return (
    <>
      <label className="flex items-start gap-2.5 text-sm">
        <input
          type="checkbox"
          className="mt-0.5 size-4 rounded border-border-strong accent-primary"
          checked={value.is_superuser}
          disabled={own}
          onChange={(e) => onChange({ ...value, is_superuser: e.target.checked })}
        />
        <span>
          <span className="block font-medium">Administrator</span>
          <span className="block text-ui text-muted-foreground">
            {own ? "Only another administrator can change this for you." : "May do everything, for every customer, and manage people."}
          </span>
        </span>
      </label>
      {!value.is_superuser && (
        <>
          <FormField
            label="Belongs to"
            hint={
              value.bank_id ? "This person sees only what belongs to this customer."
              : value.of_installation ? "This person sees what belongs to no customer. The roles below say what they may do with it."
              : "As long as nobody chooses, this person sees nothing at all."
            }
          >
            {(control) => (
              <Select
                value={value.bank_id ?? (value.of_installation ? OWN : NONE)}
                onValueChange={(v) => onChange({ ...value, bank_id: v === NONE || v === OWN ? null : v, of_installation: v === OWN })}
              >
                <SelectTrigger {...control}><SelectValue /></SelectTrigger>
                <SelectContent>
                  <SelectItem value={NONE}>Not chosen yet</SelectItem>
                  <SelectItem value={OWN}>This installation (your own company)</SelectItem>
                  {customers.data?.map((c) => <SelectItem key={c.bank_id} value={c.bank_id}>{customerName(c.bank_id, customers.data)}</SelectItem>)}
                </SelectContent>
              </Select>
            )}
          </FormField>
          <fieldset className="space-y-2">
            <legend className="text-ui font-medium text-foreground">Roles</legend>
            {roles.data?.map((r) => (
              <label key={r.name} className="flex items-start gap-2.5 text-sm">
                <input
                  type="checkbox"
                  className="mt-0.5 size-4 rounded border-border-strong accent-primary"
                  checked={value.roles.includes(r.name)}
                  onChange={(e) => toggle(r.name, e.target.checked)}
                />
                <span>
                  <span className="block">{r.label}</span>
                  {r.description && <span className="block text-ui text-muted-foreground">{r.description}</span>}
                </span>
              </label>
            ))}
          </fieldset>
        </>
      )}
    </>
  );
}
