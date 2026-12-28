import { Input } from "@/components/ui/input";
import { FieldGrid, FormField } from "@/pages/connectors/components/FormField";

interface Props {
  email: string;
  groups: string;
  onEmail: (value: string) => void;
  onGroups: (value: string) => void;
}

/** As whom to search. Without a person, only documents that everyone may see are found. */
export function AskerFields({ email, groups, onEmail, onGroups }: Props) {
  return (
    <FieldGrid>
      <FormField label="As this person" optional hint="E-mail address as the source knows it. Empty finds only what everyone may see.">
        {(control) => <Input {...control} type="email" maxLength={320} autoComplete="off" value={email} onChange={(e) => onEmail(e.target.value)} />}
      </FormField>
      <FormField label="Also in these groups" optional hint="Group names from your sign-in service, separated by commas. Groups that the source itself reports are added on their own.">
        {(control) => <Input {...control} autoComplete="off" value={groups} onChange={(e) => onGroups(e.target.value)} />}
      </FormField>
    </FieldGrid>
  );
}
