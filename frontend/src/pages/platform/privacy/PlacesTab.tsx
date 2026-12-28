import { useState } from "react";
import { MapPinned, Plus } from "lucide-react";
import { Link } from "react-router-dom";
import { loadFailed } from "@/lib/query-client";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { Input } from "@/components/ui/input";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { StatusBadge } from "@/components/ui/status-badge";
import { Textarea } from "@/components/ui/textarea";
import { FormField } from "@/pages/connectors/components/FormField";
import { useCan } from "../api";
import { FormDialog, Pick } from "./FormDialog";
import { downloadTask, TASK_STATE } from "./place-task";
import { PlaceSetup } from "./PlaceSetup";
import { ApproveRows, CompareDialog, PartList } from "./PlaceTask";
import { OUTCOME, PLACE_KIND, useConfirmations, usePlaces, useResponsible, useSend, WAY, type Confirmation, type Place } from "./api-more";

function ConfirmPlace({ item, onClose }: { item: Confirmation; onClose: () => void }) {
  const [outcome, setOutcome] = useState("");
  const [note, setNote] = useState("");
  const send = useSend("Confirmed");
  return (
    <FormDialog
      title={`Confirm ${item.name}`}
      description="The certificate will say that you confirmed this, and when. It cannot be changed afterwards."
      submit="Confirm"
      busy={send.isPending}
      valid={!!outcome && (outcome !== "expires" || !!note.trim())}
      onClose={onClose}
      onSubmit={() => send.mutate({ path: `/privacy/confirmations/${item.privacy_confirmation_id}`, body: { outcome, note: note.trim() || null } }, { onSuccess: onClose })}
    >
      {item.how && <p className="whitespace-pre-wrap text-ui text-muted-foreground">{item.how}</p>}
      <FormField label="What is true" required>
        {(control) => <Pick {...control} value={outcome} onChange={setOutcome} options={Object.entries(OUTCOME)} placeholder="Choose one" />}
      </FormField>
      <FormField label="Note" required={outcome === "expires"} optional={outcome !== "expires"} hint={`${outcome === "expires" ? "Say on which day. " : ""}Do not write the person's name or number here.`}>
        {(control) => <Textarea {...control} value={note} onChange={(e) => setNote(e.target.value)} maxLength={2000} rows={2} />}
      </FormField>
    </FormDialog>
  );
}

function ConfirmationState({ item }: { item: Confirmation }) {
  if (item.confirmed_at) return <StatusBadge kind="healthy" label={item.way === "ask" ? "Confirmed" : "Done"} size="sm" />;
  return <StatusBadge {...(TASK_STATE[item.state] ?? { kind: "lagging", label: "Open" })} size="sm" />;
}

/** The places of one request, or all that are still open. */
export function Confirmations({ requestId }: { requestId?: string }) {
  const query = useConfirmations(requestId);
  const canApprove = useCan("privacy:approve");
  const [open, setOpen] = useState<{ what: "answer" | "approve" | "compare"; item: Confirmation } | null>(null);
  const again = useSend("Looking again");
  const close = () => setOpen(null);
  const columns: DataTableColumn<Confirmation>[] = [
    {
      id: "place",
      header: "Place",
      mobile: "primary",
      cell: (c) => (
        <div className="space-y-0.5">
          <span className="block font-medium">{c.name}</span>
          {c.outcome && <span className="block whitespace-normal text-xs text-muted-foreground">{OUTCOME[c.outcome]}{c.note ? `: ${c.note}` : ""}</span>}
          {c.error && <span className="block whitespace-normal text-xs text-destructive">{c.error}</span>}
          <PartList item={c} />
        </div>
      ),
    },
    { id: "kind", header: "Kind", width: "150px", cell: (c) => PLACE_KIND[c.kind] ?? c.kind },
    { id: "state", header: "State", width: "170px", mobile: "status", cell: (c) => <ConfirmationState item={c} /> },
    { id: "who", header: requestId ? "Who" : "Responsible", cell: (c) => (c.confirmed_at && c.way !== "ask" && !c.confirmed_by ? "This product" : c.confirmed_at ? c.confirmed_by : c.responsible) ?? "Unknown user" },
    requestId
      ? { id: "when", header: "Confirmed", width: "120px", cell: (c) => <RelativeTime date={c.confirmed_at} fallback="Not yet" className="text-muted-foreground" /> }
      : { id: "request", header: "Request", width: "160px", cell: (c) => <Link className="underline" to={`/privacy/${c.erasure_request_id}`}>Due <RelativeTime date={c.deadline} /></Link> },
  ];
  return (
    <>
      <DataTable
        caption="Places outside this product"
        data={query.data}
        columns={columns}
        rowKey={(c) => c.privacy_confirmation_id}
        loading={query.isLoading}
        error={loadFailed(query) ? query.error ?? true : undefined}
        onRetry={() => query.refetch()}
        rowActions={(c) => (
          <div className="flex flex-wrap justify-end gap-2">
            {c.way === "task" && <Button size="xs" variant="outline" onClick={() => downloadTask(c)}>Download task</Button>}
            {c.way === "task" && c.mine && !c.confirmed_at && <Button size="xs" variant="outline" onClick={() => setOpen({ what: "compare", item: c })}>Is it this person?</Button>}
            {c.state === "to_approve" && canApprove && <Button size="xs" onClick={() => setOpen({ what: "approve", item: c })}>Look and approve</Button>}
            {["stuck", "to_approve", "waiting"].includes(c.state) && canApprove && !["ask", "task"].includes(c.way) && !c.confirmed_at && (
              <Button size="xs" variant="outline" disabled={again.isPending} onClick={() => again.mutate({ path: `/privacy/confirmations/${c.privacy_confirmation_id}/again` })}>Look again</Button>
            )}
            {c.mine && !c.confirmed_at && ["open", "stuck"].includes(c.state) && <Button size="xs" variant="outline" onClick={() => setOpen({ what: "answer", item: c })}>Confirm</Button>}
          </div>
        )}
        empty={<EmptyState variant="plain" size="sm" icon={<MapPinned />} title={requestId ? "No place was listed when this erasure started" : "Nothing to confirm"} />}
      />
      {open?.what === "answer" && <ConfirmPlace item={open.item} onClose={close} />}
      {open?.what === "approve" && <ApproveRows item={open.item} onClose={close} />}
      {open?.what === "compare" && <CompareDialog item={open.item} onClose={close} />}
    </>
  );
}

function PlaceDialog({ place, onClose }: { place: Place | null; onClose: () => void }) {
  const people = useResponsible();
  const [name, setName] = useState(place?.name ?? "");
  const [kind, setKind] = useState(place?.kind ?? "backup");
  const [how, setHow] = useState(place?.how ?? "");
  const [responsible, setResponsible] = useState(place?.responsible_id ?? "");
  const send = useSend(place ? "Place changed" : "Place added");
  return (
    <FormDialog
      title={place ? "Change this place" : "Add a place"}
      description="Every new erasure asks the person responsible to confirm it, or erases there by itself once you have set up how."
      submit={place ? "Save" : "Add"}
      busy={send.isPending}
      valid={!!name.trim() && !!responsible}
      onClose={onClose}
      onSubmit={() =>
        send.mutate(
          { method: place ? "put" : "post", path: `/privacy/places${place ? `/${place.privacy_place_id}` : ""}`, body: { name: name.trim(), kind, how: how.trim() || null, responsible_id: responsible } },
          { onSuccess: onClose },
        )
      }
    >
      <FormField label="Name" required>{(control) => <Input {...control} value={name} onChange={(e) => setName(e.target.value)} maxLength={255} />}</FormField>
      <FormField label="Kind">{(control) => <Pick {...control} value={kind} onChange={setKind} options={Object.entries(PLACE_KIND)} />}</FormField>
      <FormField label="Person responsible" required>
        {(control) => <Pick {...control} value={responsible} onChange={setResponsible} placeholder="Choose a user" options={(people.data ?? []).map((p) => [p.user_id, p.name])} />}
      </FormField>
      <FormField label="What to do there" optional hint="Shown to the person responsible.">
        {(control) => <Textarea {...control} value={how} onChange={(e) => setHow(e.target.value)} maxLength={2000} rows={3} />}
      </FormField>
    </FormDialog>
  );
}

export function PlacesTab() {
  const canApprove = useCan("privacy:approve");
  const query = usePlaces();
  const [editing, setEditing] = useState<Place | "new" | null>(null);
  const [setting, setSetting] = useState<Place | null>(null);
  const [retiring, setRetiring] = useState<Place | null>(null);
  const retire = useSend("Place removed from the list");
  const add = canApprove && <Button size="sm" variant="outline" onClick={() => setEditing("new")}><Plus />Add a place</Button>;
  const columns: DataTableColumn<Place>[] = [
    { id: "name", header: "Place", mobile: "primary", cell: (p) => <span className="font-medium">{p.name}</span> },
    { id: "kind", header: "Kind", width: "160px", cell: (p) => PLACE_KIND[p.kind] ?? p.kind },
    {
      id: "way",
      header: "How a person is erased",
      cell: (p) => (
        <div className="space-y-0.5">
          <span className="block">{WAY[p.way]}</span>
          {p.state && <StatusBadge kind={{ checking: "initial", working: "healthy", failed: "failed" }[p.state] as "initial"} label={{ checking: "Trying the login", working: "Login works", failed: "Login failed" }[p.state]} size="sm" />}
          {[...(p.reason ? [p.reason] : []), ...p.found].map((text) => <span key={text} className="block whitespace-normal text-xs text-muted-foreground">{text}</span>)}
        </div>
      ),
    },
    { id: "who", header: "Responsible", cell: (p) => p.responsible ?? "Unknown user" },
    { id: "how", header: "What to do there", hideBelow: "lg", cell: (p) => <span className="line-clamp-2 whitespace-normal text-muted-foreground">{p.how}</span> },
  ];
  return (
    <div className="space-y-6">
      <Section title="Still open" description="What is still open in systems outside this product. The certificate says for each whether we checked it or somebody said so."><Confirmations /></Section>
      <Section title="Places" description="Where else people's data is: backups, topics, caches, the source itself." actions={add}>
        <DataTable
          caption="Places outside this product"
          data={query.data}
          columns={columns}
          rowKey={(p) => p.privacy_place_id}
          loading={query.isLoading}
          error={loadFailed(query) ? query.error ?? true : undefined}
          onRetry={() => query.refetch()}
          rowActions={canApprove ? (p) => (
            <div className="flex gap-2">
              <Button size="xs" variant="outline" onClick={() => setSetting(p)}>Set up</Button>
              <Button size="xs" variant="outline" onClick={() => setEditing(p)}>Change</Button>
              <Button size="xs" variant="outline" onClick={() => setRetiring(p)}>Remove</Button>
            </div>
          ) : undefined}
          empty={<EmptyState variant="plain" icon={<MapPinned />} title="No place is listed" description="Until then a certificate cannot say who took care of backups, topics and caches." action={add} />}
        />
      </Section>
      {editing && <PlaceDialog place={editing === "new" ? null : editing} onClose={() => setEditing(null)} />}
      {setting && <PlaceSetup place={setting} onClose={() => setSetting(null)} />}
      <ConfirmDialog
        open={!!retiring}
        onOpenChange={(open) => !open && setRetiring(null)}
        title={`Remove ${retiring?.name} from the list?`}
        description="New erasures no longer ask about it. Questions that are already open stay open."
        confirmLabel="Remove"
        loading={retire.isPending}
        onConfirm={() => (retiring ? retire.mutateAsync({ path: `/privacy/places/${retiring.privacy_place_id}/retire` }) : undefined)}
      />
    </div>
  );
}
