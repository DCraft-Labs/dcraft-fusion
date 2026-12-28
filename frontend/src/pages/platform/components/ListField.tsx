import type { ReactNode } from "react";
import { Textarea } from "@/components/ui/textarea";
import { FormField } from "@/pages/connectors/components/FormField";

interface ListFieldProps {
  label: ReactNode;
  value: string;
  onChange: (value: string) => void;
  hint?: ReactNode;
  error?: ReactNode;
  placeholder?: string;
  optional?: boolean;
  required?: boolean;
}

/** Several values, one per line. */
export function ListField({ value, onChange, placeholder, ...field }: ListFieldProps) {
  return (
    <FormField {...field}>
      {(control) => (
        <Textarea
          {...control}
          value={value}
          onChange={(e) => onChange(e.target.value)}
          placeholder={placeholder}
          rows={3}
          spellCheck={false}
          className="font-mono text-xs"
        />
      )}
    </FormField>
  );
}
