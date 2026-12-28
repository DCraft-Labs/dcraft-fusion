import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { MapPin, RefreshCw } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { StatusBadge } from "@/components/ui/status-badge";
import { FormField } from "@/pages/connectors/components/FormField";
import { get, useCan } from "../api";
import { count, placeName, sentence } from "../labels";

interface Place {
  place: string;
  label: string;
  type: string;
  /** Typed by a person. */
  region: string | null;
  found_region: string | null;
  found_from: string | null;
  found_at: string | null;
  /** Both are known and do not say the same. */
  differs: boolean;
  country: string | null;
}

const KEY = ["platform", "residency", "places"];

function RegionDialog({ place, onClose }: { place: Place; onClose: () => void }) {
  const queryClient = useQueryClient();
  const [region, setRegion] = useState(place.region ?? "");
  const text = region.trim();
  const save = useMutation({
    mutationFn: () => api.put<Place[]>("/residency/places", { place: place.place, region: text || null }).then((r) => r.data),
    onSuccess: (places) => {
      queryClient.setQueryData(KEY, places);
      queryClient.invalidateQueries({ queryKey: ["platform", "residency"] });
      notify.success("Region saved");
      onClose();
    },
  });
  return (
    <Dialog open onOpenChange={(open) => !open && !save.isPending && onClose()}>
      <DialogContent className="max-w-md">
        <DialogHeader>
          <DialogTitle>Where is {place.label}?</DialogTitle>
          <DialogDescription>
            {place.found_region ? `Found: ${place.found_region}. If you type another region, a rule has to allow both.` : "The region could not be found, so only what you type is known."}
          </DialogDescription>
        </DialogHeader>
        <form className="contents" onSubmit={(e) => { e.preventDefault(); if (!/\s/.test(text)) save.mutate(); }}>
          <DialogBody className="space-y-3">
            {save.isError && <InlineAlert tone="error" title="Couldn't save">{formatApiDetail(save.error)}</InlineAlert>}
            <FormField label="Region" optional hint="A cloud region such as eu-central-1, or a country code such as de. Empty uses what was found." error={/\s/.test(text) ? "A region has no spaces" : undefined}>
              {(control) => <Input {...control} value={region} onChange={(e) => setRegion(e.target.value)} maxLength={60} spellCheck={false} autoCapitalize="off" className="font-mono" />}
            </FormField>
          </DialogBody>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose} disabled={save.isPending}>Cancel</Button>
            <Button type="submit" loading={save.isPending}>Save</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

const columns: DataTableColumn<Place>[] = [
  { id: "label", header: "Place", mobile: "primary", sortable: true, sortValue: (p) => p.label, cell: (p) => <span className="font-medium">{placeName(p.label)}</span> },
  {
    id: "region",
    header: "Region",
    width: "220px",
    mobile: "status",
    sortable: true,
    sortValue: (p) => p.region ?? p.found_region,
    cell: (p) =>
      p.differs ? <StatusBadge kind="failed" size="sm" label={`${p.region} typed, ${p.found_region} found`} /> :
      p.region ?? p.found_region ?? <StatusBadge kind="lagging" label="Not known" size="sm" variant="plain" />,
  },
  { id: "country", header: "Country", width: "100px", cell: (p) => p.country?.toUpperCase() ?? <span className="text-faint">Not known</span> },
  { id: "from", header: "How we know", cell: (p) => (p.region ? "Typed by a person" : p.found_region ? sentence(p.found_from ?? "Found") : <span className="text-muted-foreground">Nothing in its settings or address says it</span>) },
];

/** Sources, destinations and embedding servers. Rules on copies compare these regions. */
export function PlacesTable() {
  const queryClient = useQueryClient();
  const canWrite = useCan("platform:write");
  const query = useQuery({ queryKey: KEY, queryFn: () => get<Place[]>("/residency/places") });
  const [editing, setEditing] = useState<Place | null>(null);
  const find = useMutation({
    mutationFn: () => api.post<Place[]>("/residency/places/find").then((r) => r.data),
    onSuccess: (places) => {
      queryClient.setQueryData(KEY, places);
      notify.success("Looked for every region again");
    },
    onError: (err) => notify.error("Couldn't look for the regions", { description: formatApiDetail(err) }),
  });
  const differ = query.data?.filter((p) => p.differs).length ?? 0;
  const unknown = query.data?.filter((p) => !p.region && !p.found_region).length ?? 0;

  return (
    <div className="space-y-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <p className="text-ui text-muted-foreground">Regions are looked for once a day, in the settings, the address and at the cloud provider.</p>
        {canWrite && <Button size="sm" variant="outline" loading={find.isPending} onClick={() => find.mutate()}><RefreshCw />Look again now</Button>}
      </div>
      <StaleNotice queries={[query]} />
      {differ > 0 && <InlineAlert tone="warning" title={`${count(differ, "typed region")} ${differ === 1 ? "differs" : "differ"} from what was found`}>Until that is settled, a rule has to allow both regions.</InlineAlert>}
      {unknown > 0 && <InlineAlert tone="info">{count(unknown, "place")} without a known region. An enforced residency rule refuses copies of personal data there.</InlineAlert>}
      <DataTable
        caption="Where sources, destinations and embedding servers are"
        data={query.data}
        columns={columns}
        rowKey={(p) => p.place}
        mobileFacts={3}
        loading={query.isLoading}
        error={loadFailed(query) ? query.error ?? true : undefined}
        onRetry={() => query.refetch()}
        rowActions={canWrite ? (p) => <Button size="xs" variant="outline" aria-label={`Set the region of ${p.label}`} onClick={() => setEditing(p)}>{p.region ? "Change" : "Set region"}</Button> : undefined}
        empty={<EmptyState variant="plain" icon={<MapPin />} title="No source or destination yet" description="They appear here as soon as you add one." />}
      />
      {editing && <RegionDialog place={editing} onClose={() => setEditing(null)} />}
    </div>
  );
}
