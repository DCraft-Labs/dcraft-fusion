import { useMemo, useState } from "react";
import { Table2 } from "lucide-react";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { SearchInput } from "@/components/ui/filter-bar";
import { Badge } from "@/components/ui/badge";
import { Select, SelectTrigger, SelectValue, SelectContent, SelectItem } from "@/components/ui/select";
import { formatNumber } from "@/lib/utils";
import { cn } from "@/lib/utils";
import type { SchemaColumn, SchemaTable } from "./schema-tables";

const tableLabel = (t: SchemaTable) => `${t.schema_name ? `${t.schema_name}.` : ""}${t.table_name ?? t.name ?? ""}`;

const columnCols: DataTableColumn<SchemaColumn>[] = [
  { id: "name", header: "Column", cell: (c) => c.column_name, mono: true, sortable: true, sortValue: (c) => c.column_name, mobile: "primary" },
  { id: "type", header: "Type", cell: (c) => <span className="text-muted-foreground">{c.data_type}</span>, mono: true, mobile: "secondary", mobileLabel: "Type" },
  { id: "null", header: "Nullable", cell: (c) => (c.is_nullable ? "Yes" : "No"), width: "100px", mobile: "secondary", mobileLabel: "Nullable" },
  {
    id: "key",
    header: "Key",
    cell: (c) => (c.is_primary_key ? <Badge variant="mono">PK</Badge> : null),
    width: "70px",
    mobile: "status",
  },
];

/** Master-detail browser: pick a table, see its columns. */
export function SchemaBrowser({ tables }: { tables: SchemaTable[] }) {
  const [query, setQuery] = useState("");
  const [selected, setSelected] = useState<string | null>(null);

  const visible = useMemo(
    () => tables.filter((t) => tableLabel(t).toLowerCase().includes(query.toLowerCase())),
    [tables, query],
  );
  const current = tables.find((t) => tableLabel(t) === selected) ?? tables[0];

  if (tables.length === 0) {
    return (
      <EmptyState
        icon={<Table2 />}
        title="No tables discovered yet"
        description="Run discovery to read this source's tables and columns. The list is used when you choose what a connection copies."
        size="sm"
      />
    );
  }

  const currentLabel = current ? tableLabel(current) : "";

  return (
    <div className="grid min-w-0 gap-4 lg:grid-cols-[minmax(14rem,18rem)_minmax(0,1fr)]">
      <div className="min-w-0 lg:hidden">
        <Select value={currentLabel} onValueChange={setSelected}>
          <SelectTrigger aria-label="Table" className="font-mono text-xs">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            {tables.map((t) => (
              <SelectItem key={tableLabel(t)} value={tableLabel(t)}>
                {tableLabel(t)}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      </div>

      <div className="hidden min-w-0 flex-col gap-2 lg:flex">
        {tables.length > 8 && <SearchInput value={query} onValueChange={setQuery} placeholder="Filter tables" />}
        <ul className="max-h-[28rem] space-y-0.5 overflow-y-auto rounded-lg border border-border bg-card p-1" aria-label="Tables">
          {visible.map((t) => {
            const label = tableLabel(t);
            const active = label === currentLabel;
            return (
              <li key={label}>
                <button
                  type="button"
                  onClick={() => setSelected(label)}
                  aria-current={active ? "true" : undefined}
                  className={cn(
                    "flex w-full min-w-0 items-center justify-between gap-3 rounded-md px-2.5 py-1.5 text-left text-ui outline-none transition-colors duration-150",
                    "hover:bg-surface-3 focus-visible:ring-3 focus-visible:ring-ring/30",
                    active ? "bg-surface-3 text-foreground" : "text-muted-foreground",
                  )}
                >
                  <span className="min-w-0 truncate font-mono text-xs">{label}</span>
                  <span className="num shrink-0 text-xs text-faint">{formatNumber(t.columns?.length ?? 0)}</span>
                </button>
              </li>
            );
          })}
          {visible.length === 0 && <li className="px-2.5 py-3 text-ui text-muted-foreground">No tables match.</li>}
        </ul>
      </div>

      <div className="min-w-0">
        <p className="mb-2 text-ui text-muted-foreground">
          <span className="font-mono text-xs text-foreground">{currentLabel}</span> · <span className="num">{formatNumber(current?.columns?.length ?? 0)}</span> columns
        </p>
        <DataTable
          caption={`Columns of ${currentLabel}`}
          data={current?.columns ?? []}
          columns={columnCols}
          rowKey={(c, i) => `${c.column_name ?? ""}-${i}`}
          maxHeight="26rem"
          density="compact"
          mobileFacts={2}
        />
      </div>
    </div>
  );
}
