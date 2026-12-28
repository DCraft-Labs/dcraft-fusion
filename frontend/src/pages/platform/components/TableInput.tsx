import { useId } from "react";
import { Input } from "@/components/ui/input";
import { useLakeTables } from "../api";

interface TableInputProps {
  id?: string;
  value: string;
  onChange: (tableRef: string) => void;
  "aria-describedby"?: string;
  "aria-invalid"?: boolean;
}

export const TABLE_REF = /^[^.\s]+\.[^.\s]+$/;

/** A table as "schema.table", with the known ones offered. Any other name can be typed. */
export function TableInput({ value, onChange, ...control }: TableInputProps) {
  const listId = useId();
  const tables = useLakeTables();
  return (
    <>
      <Input
        {...control}
        value={value}
        onChange={(e) => onChange(e.target.value)}
        list={listId}
        placeholder="schema.table"
        autoComplete="off"
        spellCheck={false}
        className="font-mono"
      />
      <datalist id={listId}>
        {(tables.data ?? []).map((t) => (
          <option key={t.table_ref} value={t.table_ref} />
        ))}
      </datalist>
    </>
  );
}
