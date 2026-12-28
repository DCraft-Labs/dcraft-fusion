import { useState } from "react";
import { api } from "@/lib/api";
import { Button } from "@/components/ui/button";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { FieldGrid, FormField } from "@/pages/connectors/components/FormField";
import type { Connector } from "../api";
import { SettingsFields } from "../SettingsFields";
import { useSystemForm } from "../settings";
import { lines, post, useCollections, useSend, type OutsideStore } from "./api";

const NOTHING = "__nothing__";
/** What each store calls the place of its entries. */
const PLACE: Record<string, string> = { pgvector: "Table", qdrant: "Collection", opensearch: "Index", elasticsearch: "Index", pinecone: "Namespace" };

/** Adds a store that is only read, or changes one. */
export function OutsideDialog({ saved, types, onClose }: { saved?: OutsideStore; types: Connector[]; onClose: () => void }) {
  const [kind, setKind] = useState(saved?.connector_type ?? types[0]?.connector_type);
  const connector = types.find((t) => t.connector_type === kind);
  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="max-w-2xl">
        <DialogHeader>
          <DialogTitle>{saved ? `Change ${saved.name}` : "Add a store to scan"}</DialogTitle>
          <DialogDescription>Use a login that may only read. Nothing is ever written into this store.</DialogDescription>
        </DialogHeader>
        {connector && <Form key={kind} connector={connector} saved={saved} types={types} onKind={setKind} onClose={onClose} />}
      </DialogContent>
    </Dialog>
  );
}

interface FormProps {
  connector: Connector;
  saved?: OutsideStore;
  types: Connector[];
  onKind: (kind: string) => void;
  onClose: () => void;
}

function Form({ connector, saved, types, onKind, onClose }: FormProps) {
  const kind = connector.connector_type;
  const collections = useCollections();
  const form = useSystemForm(connector, saved ? { name: saved.name, settings: saved.settings } : null);
  const m = saved?.mapping;
  const [map, setMap] = useState({
    schema: m?.schema || (kind === "pgvector" ? "public" : ""), collection: m?.collection ?? "", id_field: m?.id_field ?? "",
    text_fields: m?.text_fields.join(", ") ?? "", rights_fields: m?.rights_fields.join(", ") ?? "", document_field: m?.document_field ?? "",
  });
  const [most, setMost] = useState(String(saved?.most ?? 2000));
  const [compare, setCompare] = useState(saved?.compare_id ?? "");
  const set = (key: keyof typeof map) => (e: { target: { value: string } }) => setMap((all) => ({ ...all, [key]: e.target.value }));
  const missing = {
    collection: kind !== "pinecone" && !map.collection.trim(),
    id_field: kind === "pgvector" && !map.id_field.trim(),
    text_fields: lines(map.text_fields).length === 0,
    document_field: !!compare && !map.document_field.trim(),
    most: !/^\d+$/.test(most) || Number(most) < 1 || Number(most) > 20000,
  };
  const error = (key: keyof typeof missing, text: string) => (form.tried && missing[key] ? text : undefined);

  const save = useSend(
    async () => {
      const body = {
        name: form.name.trim(), settings: form.settings, most: Number(most), compare_id: compare || null,
        mapping: { schema: map.schema.trim(), collection: map.collection.trim(), id_field: map.id_field.trim(), text_fields: lines(map.text_fields), rights_fields: lines(map.rights_fields), document_field: map.document_field.trim() },
      };
      if (saved) await api.patch(`/search/outside/${saved.store_id}`, body);
      else await post("/search/outside", { ...body, connector_type: kind });
      onClose();
    },
    "Saved",
    "The store was not saved",
  );
  const submit = () => {
    if (form.attempt() && !Object.values(missing).some(Boolean)) save.mutate(undefined);
  };

  return (
    <form className="contents" autoComplete="off" onSubmit={(e) => { e.preventDefault(); submit(); }}>
      <DialogBody className="space-y-6">
        <FieldGrid>
          <FormField label="Name" required error={form.tried ? form.nameError : undefined}>
            {(control) => <Input {...control} maxLength={100} value={form.name} onChange={(e) => form.setName(e.target.value)} />}
          </FormField>
          <FormField label="Kind">
            {({ id, ...a11y }) => (
              <Select value={kind} onValueChange={onKind} disabled={!!saved}>
                <SelectTrigger id={id} {...a11y}><SelectValue /></SelectTrigger>
                <SelectContent>{types.map((t) => <SelectItem key={t.connector_type} value={t.connector_type}>{t.name}</SelectItem>)}</SelectContent>
              </Select>
            )}
          </FormField>
        </FieldGrid>
        <SettingsFields form={form} />
        <FieldGrid>
          {kind === "pgvector" && <FormField label="Schema">{(control) => <Input {...control} value={map.schema} onChange={set("schema")} />}</FormField>}
          <FormField label={PLACE[kind] ?? "Collection"} required={kind !== "pinecone"} optional={kind === "pinecone"} hint={kind === "pinecone" ? "Empty is the default namespace." : undefined} error={error("collection", "Enter its name")}>
            {(control) => <Input {...control} value={map.collection} onChange={set("collection")} />}
          </FormField>
          {kind === "pgvector" && <FormField label="Column with the ID" required error={error("id_field", "Enter the column")}>{(control) => <Input {...control} value={map.id_field} onChange={set("id_field")} />}</FormField>}
          <FormField label="Fields with text" required hint="Several separated by commas." error={error("text_fields", "Enter at least one field")}>
            {(control) => <Input {...control} value={map.text_fields} onChange={set("text_fields")} />}
          </FormField>
          <FormField label="Fields with rights" optional hint="Who may see an entry. Without them, rights are not checked.">
            {(control) => <Input {...control} value={map.rights_fields} onChange={set("rights_fields")} />}
          </FormField>
          <FormField label="Field that names the source document" required={!!compare} optional={!compare} error={error("document_field", "Needed for the comparison")}>
            {(control) => <Input {...control} value={map.document_field} onChange={set("document_field")} />}
          </FormField>
          <FormField label="Compare with this collection" optional hint="One of yours with the same documents. It knows the rights at the source and what is gone.">
            {({ id, ...a11y }) => (
              <Select value={compare || NOTHING} onValueChange={(v) => setCompare(v === NOTHING ? "" : v)}>
                <SelectTrigger id={id} {...a11y}><SelectValue /></SelectTrigger>
                <SelectContent>
                  <SelectItem value={NOTHING}>Do not compare</SelectItem>
                  {collections.data?.map((c) => <SelectItem key={c.collection_id} value={c.collection_id}>{c.name}</SelectItem>)}
                </SelectContent>
              </Select>
            )}
          </FormField>
          <FormField label="Entries to look at" hint="At most 20,000 in one scan." error={missing.most ? "Enter a number between 1 and 20000" : undefined}>
            {(control) => <Input {...control} inputMode="numeric" value={most} onChange={(e) => setMost(e.target.value)} />}
          </FormField>
        </FieldGrid>
      </DialogBody>
      <DialogFooter>
        <Button type="button" variant="outline" onClick={onClose} disabled={save.isPending}>Cancel</Button>
        <Button type="submit" loading={save.isPending}>Save</Button>
      </DialogFooter>
    </form>
  );
}
