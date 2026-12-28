import { Link } from "react-router-dom";
import { InlineAlert } from "@/components/ui/inline-alert";
import { useLeftOut } from "./api";

/** On the tags of a table: columns that are missing on purpose, so nobody looks for them. */
export function LeftOutNote({ tableRef }: { tableRef: string }) {
  const { data } = useLeftOut(tableRef);
  if (!data?.length) return null;
  return (
    <InlineAlert tone="neutral" title="Some columns are left out on purpose">
      <ul className="space-y-1">
        {data.map((c) => (
          <li key={c.connection_id}>
            <Link to={`/connections/${c.connection_id}`} className="text-accent-text hover:underline">{c.connection_name}</Link>
            {c.columns.length > 0 && <> does not copy <span className="font-mono text-xs">{c.columns.join(", ")}</span>.</>}
            {c.emptied.length > 0 && <> {c.columns.length > 0 ? "Copied earlier and empty now" : "sends no values any more for"}: <span className="font-mono text-xs">{c.emptied.join(", ")}</span>. Older versions of the table can still hold them.</>}
          </li>
        ))}
      </ul>
    </InlineAlert>
  );
}
