import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Plug, Search, SearchX } from "lucide-react";
import { fetchAll } from "@/lib/api";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { formatApiDetail } from "@/lib/api-errors";
import { EmptyState } from "@/components/ui/empty-state";
import { ErrorState } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Skeleton } from "@/components/ui/skeleton";
import { ConnectorPicker, type PickerOption } from "@/pages/connectors/components/ConnectorPicker";
import { abilityOf, builtIn, findConnector, GROUPS, useConnectTypes, type Category, type SystemGroup } from "./api";
import { SystemIcon } from "./SystemIcon";

interface Definition {
  connector_id: string;
  connector_name: string;
  connector_type: string;
  category: Category;
  is_active?: boolean;
}

interface TypePickerProps {
  category: Category;
  value: string;
  onChange: (type: string) => void;
}

/** Every type that can be connected, by group. Only types that the server returns and that are switched on. */
export function TypePicker({ category, value, onChange }: TypePickerProps) {
  const definitions = useQuery({
    queryKey: ["connector-definitions", "all"],
    queryFn: () => fetchAll<Definition>("/connector-definitions", "connectors"),
  });
  const types = useConnectTypes();
  const [search, setSearch] = useState("");

  if (definitions.isLoading || types.isLoading) {
    return (
      <div className="grid gap-3 min-[480px]:grid-cols-2 lg:grid-cols-3">
        {[0, 1, 2].map((i) => (
          <Skeleton key={i} className="h-18 rounded-lg" />
        ))}
      </div>
    );
  }
  if (!definitions.data) {
    return (
      <ErrorState
        title="Couldn't load the list of types"
        error={definitions.error}
        onRetry={() => definitions.refetch()}
        retrying={definitions.isFetching}
      />
    );
  }

  const byGroup = new Map<SystemGroup, PickerOption[]>();
  const seen = new Set<string>();
  for (const d of definitions.data) {
    if (d.category !== category || d.is_active === false || seen.has(d.connector_type)) continue;
    const own = builtIn(category, d.connector_type);
    const described = own ? undefined : findConnector(types.data, category, d.connector_type);
    const group = own?.group ?? described?.group;
    if (!group) continue;
    // A login for query history can share its type with a destination.
    seen.add(d.connector_type);
    byGroup.set(group, [
      ...(byGroup.get(group) ?? []),
      {
        key: d.connector_id,
        type: d.connector_type,
        name: described?.name ?? d.connector_name,
        note: described && abilityOf(described),
        icon: described && <SystemIcon type={d.connector_type} category={category} size={24} />,
      },
    ]);
  }
  const groups = GROUPS.filter(([group]) => byGroup.has(group));
  const words = search.trim().toLowerCase();
  const found = groups
    .map(([group, label]) => {
      const options = byGroup.get(group)!;
      // The name of a group finds all of it.
      const whole = label.toLowerCase().includes(words);
      return { group, label, options: whole ? options : options.filter((o) => `${o.name} ${o.type}`.toLowerCase().includes(words)) };
    })
    .filter((g) => g.options.length > 0);
  const total = [...byGroup.values()].reduce((sum, options) => sum + options.length, 0);

  return (
    <div className="space-y-6">
      {types.isError && !types.data && (
        <InlineAlert tone="warning" title="Some types could not be loaded">
          {formatApiDetail(types.error)}
        </InlineAlert>
      )}
      {groups.length === 0 && (
        <EmptyState
          icon={<Plug />}
          title={`No ${category} types installed`}
          description="The list is created when the platform is installed. Ask your administrator to run the seed step."
        />
      )}
      {total > 8 && (
        <div className="relative max-w-sm">
          <Search className="pointer-events-none absolute left-3 top-1/2 size-4 -translate-y-1/2 text-faint" aria-hidden="true" />
          <Input type="search" className="pl-9" aria-label="Find a type" placeholder="Find a type" value={search} onChange={(e) => setSearch(e.target.value)} />
        </div>
      )}
      <p className="sr-only" role="status">{words && `${found.reduce((sum, g) => sum + g.options.length, 0)} of ${total} types`}</p>
      {words && found.length === 0 && (
        <EmptyState
          size="sm"
          icon={<SearchX />}
          title={`No type matches "${search.trim()}"`}
          description={category === "source" ? "Another system can often be read as a REST API, or send its changes by webhook." : undefined}
          action={<Button variant="outline" size="sm" onClick={() => setSearch("")}>Show all types</Button>}
        />
      )}
      {found.map(({ group, label, options }) => (
        <section key={group} className="space-y-2.5">
          <h3 className="type-label">{label}</h3>
          <ConnectorPicker options={options} value={value} onChange={onChange} label={label} />
        </section>
      ))}
    </div>
  );
}
