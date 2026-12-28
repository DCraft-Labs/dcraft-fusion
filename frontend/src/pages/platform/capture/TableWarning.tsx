import { CodeBlock } from "@/components/ui/code-block";
import { InlineAlert } from "@/components/ui/inline-alert";
import { useTableChecks } from "./api";

export function LinesToRun({ sql }: { sql: string }) {
  return <CodeBlock className="mt-2" title="For the owner of the tables" language="sql" code={sql} maxHeight="12rem" />;
}

/** Says which of the chosen tables would stop the whole source, before they are copied. */
export function TableWarning({ sourceId, tables }: { sourceId?: string; tables: { schema?: string; name: string }[] }) {
  const asked = tables.map((t) => ({ schema_name: t.schema ?? "", table_name: t.name }));
  const { data } = useTableChecks(sourceId, asked);
  if (!data || tables.length === 0) return null;
  if (data.not_checked) return <InlineAlert tone="neutral">{data.not_checked}</InlineAlert>;
  if (data.problems.length === 0) return null;
  return (
    <InlineAlert tone="warning" title="Some of these tables cannot be copied yet">
      {data.text}
      {data.sql && <LinesToRun sql={data.sql} />}
    </InlineAlert>
  );
}
