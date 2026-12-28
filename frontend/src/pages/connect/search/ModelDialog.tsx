import { useState } from "react";
import { Button } from "@/components/ui/button";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { FieldGrid, FormField } from "@/pages/connectors/components/FormField";
import { HIDDEN } from "../settings";
import { ReloadList } from "./ReloadList";
import { FORMS, post, useSend, type StoreModel } from "./api";

const METRICS = [["cosine", "Cosine"], ["dot", "Dot product"], ["l2", "Euclidean"]] as const;
const whole = (v: string, from: number, to: number) => /^\d+$/.test(v) && Number(v) >= from && Number(v) <= to;

/** Starts a second copy with another model, other pieces or other word forms. */
export function ModelDialog({ store, onClose }: { store: StoreModel; onClose: () => void }) {
  const now = store.current;
  const text = (key: string, fallback = "") => String(now[key] ?? fallback);
  const [f, setF] = useState({
    embed_url: text("embed_url"), embed_region: text("embed_region"), embed_auth: text("embed_auth", "bearer"), embed_api_key: "",
    embed_model: text("embed_model"), embed_dimensions: text("embed_dimensions"), metric: text("metric", "cosine"), piece_size: text("piece_size", "1500"), piece_overlap: text("piece_overlap", "200"), word_forms: text("word_forms"), index: "",
  });
  const [ask, setAsk] = useState(false);
  const [itself, setItself] = useState(false);
  const set = (key: keyof typeof f) => (value: string) => setF((all) => ({ ...all, [key]: value }));
  const input = (key: keyof typeof f, extra: Record<string, unknown> = {}) => (control: object) => (
    <Input {...control} {...extra} value={f[key]} onChange={(e) => set(key)(e.target.value)} />
  );
  const sameServer = f.embed_url.trim() === text("embed_url") && f.embed_auth === text("embed_auth", "bearer");
  const hasKey = now.embed_api_key === HIDDEN;
  const sizesOk = whole(f.piece_size, 100, 20000) && whole(f.piece_overlap, 0, 10000) && Number(f.piece_overlap) < Number(f.piece_size);
  const ready = f.embed_url.trim() && f.embed_model.trim() && whole(f.embed_dimensions, 1, 16000) && sizesOk;

  const start = useSend(
    async () => {
      await post(`/search/models/${store.destination_id}/change`, {
        embed_url: f.embed_url.trim(), embed_region: f.embed_region.trim() || null, embed_auth: f.embed_auth, embed_api_key: f.embed_api_key || null,
        embed_model: f.embed_model.trim(), embed_dimensions: Number(f.embed_dimensions), embed_send_dimensions: ask, metric: f.metric,
        piece_size: Number(f.piece_size), piece_overlap: Number(f.piece_overlap), word_forms: f.word_forms, index: f.index.trim() || null, switch_itself: itself,
      });
      onClose();
    },
    "The second copy is being written",
    "The change was not started",
  );

  return (
    <Dialog open onOpenChange={(open) => !open && !start.isPending && onClose()}>
      <DialogContent className="max-w-2xl">
        <DialogHeader>
          <DialogTitle>Change the model or the index of {store.destination_name}</DialogTitle>
          <DialogDescription>A second copy is written beside the one in use. Nothing changes for people who search until you switch.</DialogDescription>
        </DialogHeader>
        <form className="contents" autoComplete="off" onSubmit={(e) => { e.preventDefault(); start.mutate(undefined); }}>
          <DialogBody className="space-y-4">
            <FieldGrid>
              <FormField label="Embedding server" required className="sm:col-span-2" hint="The full address up to /v1, as in the settings of the store.">{input("embed_url")}</FormField>
              <FormField label="Model" required>{input("embed_model")}</FormField>
              <FormField label="Dimensions" required hint="How many numbers the model returns.">{input("embed_dimensions", { inputMode: "numeric" })}</FormField>
              <FormField label="Key" optional={sameServer && hasKey} hint={hasKey && sameServer ? "Empty uses the saved key." : hasKey ? "The saved key is not sent to another server. Enter the key of this one." : undefined}>
                {input("embed_api_key", { type: "password", autoComplete: "new-password" })}
              </FormField>
              <FormField label="How the key is sent">
                {({ id, ...a11y }) => (
                  <Select value={f.embed_auth} onValueChange={set("embed_auth")}>
                    <SelectTrigger id={id} {...a11y}><SelectValue /></SelectTrigger>
                    <SelectContent><SelectItem value="bearer">Authorization: Bearer</SelectItem><SelectItem value="api-key">api-key header (Azure)</SelectItem></SelectContent>
                  </Select>
                )}
              </FormField>
              <FormField label="Region of the server" optional hint="Checked against your residency rules.">{input("embed_region")}</FormField>
              <FormField label="Distance">
                {({ id, ...a11y }) => (
                  <Select value={f.metric} onValueChange={set("metric")}>
                    <SelectTrigger id={id} {...a11y}><SelectValue /></SelectTrigger>
                    <SelectContent>{METRICS.map(([v, label]) => <SelectItem key={v} value={v}>{label}</SelectItem>)}</SelectContent>
                  </Select>
                )}
              </FormField>
              <FormField label="Characters per piece" error={sizesOk ? undefined : "Between 100 and 20000, and more than the shared part"}>{input("piece_size", { inputMode: "numeric" })}</FormField>
              <FormField label="Characters two pieces share">{input("piece_overlap", { inputMode: "numeric" })}</FormField>
              <FormField label="Word forms" className="sm:col-span-2" hint={store.connector_type === "pinecone" && f.metric !== "dot" ? "Pinecone searches words only with a language chosen here and the distance Dot product." : "With a language, Rechnung also finds Rechnungen."}>
                {({ id, ...a11y }) => (
                  <Select value={f.word_forms || "none"} onValueChange={(v) => set("word_forms")(v === "none" ? "" : v)}>
                    <SelectTrigger id={id} {...a11y}><SelectValue /></SelectTrigger>
                    <SelectContent>{Object.entries(FORMS).map(([v, label]) => <SelectItem key={v || "none"} value={v || "none"}>{label}</SelectItem>)}</SelectContent>
                  </Select>
                )}
              </FormField>
              {store.connector_type === "pinecone" && (
                <FormField label="Index for the new model" optional className="sm:col-span-2" hint="A Pinecone index has fixed dimensions and one distance. Create a second one if yours change.">{input("index")}</FormField>
              )}
              <FormField label="Ask the model for this many dimensions" className="sm:col-span-2" hint="Only for models that can return shorter vectors.">
                {({ id, ...a11y }) => <Switch id={id} {...a11y} checked={ask} onCheckedChange={setAsk} />}
              </FormField>
              <FormField label="Switch by itself" className="sm:col-span-2" hint={store.measured.length > 0 ? "When the second copy is complete and answers the test questions at least as well. A worse result keeps the old index, and raises an alert." : "Needs test questions on the Quality tab of a collection in this store. Without them nobody knows whether the answers get worse."}>
                {({ id, ...a11y }) => <Switch id={id} {...a11y} checked={itself} disabled={store.measured.length === 0} onCheckedChange={setItself} />}
              </FormField>
            </FieldGrid>
            <InlineAlert tone="warning" title="The sources are read again">
              <p>To fill the second copy, these connections load all their tables again. All texts go to the new embedding server, which costs money there. The store needs room for both copies.</p>
              <ReloadList connections={store.would_reload} />
            </InlineAlert>
          </DialogBody>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose} disabled={start.isPending}>Cancel</Button>
            <Button type="submit" loading={start.isPending} disabled={!ready}>Start the second copy</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
