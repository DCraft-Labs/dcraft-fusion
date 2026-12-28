import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Plus, X } from "lucide-react";
import { fetchAll } from "@/lib/api";
import { Button } from "@/components/ui/button";
import { CodeBlock } from "@/components/ui/code-block";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Skeleton } from "@/components/ui/skeleton";
import { Switch } from "@/components/ui/switch";
import { Textarea } from "@/components/ui/textarea";
import { FieldGrid, FormField } from "@/pages/connectors/components/FormField";
import { get } from "../api";
import { AppLogin, NoWay } from "./AppPlace";
import { APP_ABOUT, appReady, appSettings } from "./app-places";
import { FormDialog, Pick } from "./FormDialog";
import { isApp, useSend, WAY, type Place, type Way } from "./api-more";

interface Item {
  schema?: string;
  name: string;
  column?: string;
  type?: string;
  in_value?: boolean;
}
type Settings = Record<string, string | number | boolean>;
interface Setup {
  way: Way;
  has_login: boolean;
  setup: { source_id?: string; username?: string; items?: Item[]; settings?: Settings; url?: string; deadline_days?: number };
}
interface SourceRow {
  source_id: string;
  source_name: string;
}

const ABOUT: Record<Way, string> = {
  ...APP_ABOUT,
  ask: "The person responsible is asked for every erasure and says what was done. This product does nothing there.",
  database: "For every erasure we count the rows, a second person approves the numbers, and then the rows are deleted in one transaction. Foreign keys are followed. The product looks again afterwards.",
  task: "The owner gets a signed document with the tables and the day. It does not name the person. When the owner says that it is done, we look into the tables, if you choose a source.",
  kafka: "Topics that Kafka compacts get a tombstone for each key of the person. Topics with a time limit get the day by which everything is gone. A topic with neither is reported, because nothing can be erased from it.",
  redis: "Keys, or entries in hashes and sets, are deleted. Write {person} where the person's value stands in the name of a key.",
  feast: "The person's rows in the online store are deleted. Only for a store in Redis with key format version 3. The offline store is a table or a file and needs a place of its own.",
  webhook: "We send a signed message \"erase this person\" with the person's value and a day, and wait for a signed answer with a proof. The proof is kept, but not checked by this product.",
};
const ITEMS: Partial<Record<Way, { title: string; name: string; column?: string }>> = {
  database: { title: "Tables", name: "Table or collection", column: "Column with the person" },
  task: { title: "Tables", name: "Table or collection", column: "Column with the person" },
  kafka: { title: "Topics", name: "Topic", column: "Field with the person" },
  redis: { title: "Keys", name: "Key" },
  feast: { title: "Entities", name: "Join key" },
  salesforce: { title: "Objects", name: "Object", column: "Field with the e-mail address" },
};
const SALESFORCE: Item[] = [{ name: "Contact", column: "Email" }, { name: "Lead", column: "Email" }];
const REDIS_TYPES: [string, string][] = [["key", "Whole key"], ["hash", "Field of a hash"], ["set", "Member of a set"], ["sorted set", "Member of a sorted set"]];

function Items({ way, items, onChange }: { way: Way; items: Item[]; onChange: (items: Item[]) => void }) {
  const text = ITEMS[way];
  if (!text) return null;
  const set = (at: number, change: Partial<Item>) => onChange(items.map((item, i) => (i === at ? { ...item, ...change } : item)));
  return (
    <fieldset className="space-y-2">
      <legend className="text-ui font-medium">{text.title}</legend>
      {items.map((item, at) => (
        <div key={at} className="flex items-start gap-2">
          <div className="grid flex-1 grid-cols-1 gap-2 sm:grid-cols-2">
            {["database", "task"].includes(way) && <Input aria-label="Schema" placeholder="Schema" value={item.schema ?? ""} onChange={(e) => set(at, { schema: e.target.value })} />}
            <Input aria-label={text.name} placeholder={way === "redis" ? "profile:{person}" : text.name} value={item.name} onChange={(e) => set(at, { name: e.target.value })} />
            {text.column && <Input aria-label={text.column} placeholder={text.column} value={item.column ?? ""} onChange={(e) => set(at, { column: e.target.value })} />}
            {way === "redis" && <Pick value={item.type ?? "key"} onChange={(type) => set(at, { type })} options={REDIS_TYPES} />}
            {way === "kafka" && (
              <label className="flex items-center gap-2 text-ui">
                <Switch checked={!!item.in_value} onCheckedChange={(in_value) => set(at, { in_value })} />The field is in the value, not in the key
              </label>
            )}
          </div>
          <Button type="button" size="xs" variant="ghost" aria-label={`Remove ${item.name || "this line"}`} onClick={() => onChange(items.filter((_, i) => i !== at))}><X /></Button>
        </div>
      ))}
      <Button type="button" size="xs" variant="outline" onClick={() => onChange([...items, { name: "" }])}><Plus />Add a line</Button>
    </fieldset>
  );
}

function RedisLogin({ settings, hasLogin, feast, password, onPassword, onChange }: { settings: Settings; hasLogin: boolean; feast: boolean; password: string; onPassword: (p: string) => void; onChange: (s: Settings) => void }) {
  const text = (key: string) => String(settings[key] ?? "");
  const set = (key: string, value: string | number | boolean) => onChange({ ...settings, [key]: value });
  const number = (key: string, value: string) => /^\d*$/.test(value) && set(key, value === "" ? "" : Number(value));
  return (
    <>
      <FieldGrid>
        <FormField label="Host" required>{(control) => <Input {...control} value={text("host")} onChange={(e) => set("host", e.target.value)} />}</FormField>
        <FormField label="Port">{(control) => <Input {...control} inputMode="numeric" placeholder="6379" value={text("port")} onChange={(e) => number("port", e.target.value)} />}</FormField>
        <FormField label="User name" optional>{(control) => <Input {...control} value={text("username")} onChange={(e) => set("username", e.target.value)} />}</FormField>
        <FormField label="Password" optional hint={hasLogin ? "Leave empty to keep the stored one." : undefined}>
          {(control) => <Input {...control} type="password" autoComplete="new-password" value={password} onChange={(e) => onPassword(e.target.value)} />}
        </FormField>
        <FormField label="Database number" optional>{(control) => <Input {...control} inputMode="numeric" placeholder="0" value={text("database")} onChange={(e) => number("database", e.target.value)} />}</FormField>
        {feast && <FormField label="Feast project" required>{(control) => <Input {...control} value={text("project")} onChange={(e) => set("project", e.target.value)} />}</FormField>}
      </FieldGrid>
      <label className="flex items-center gap-2 text-ui"><Switch checked={!!settings.tls} onCheckedChange={(v) => set("tls", v)} />Encrypted connection (TLS)</label>
      <label className="flex items-center gap-2 text-ui"><Switch checked={!!settings.cluster} onCheckedChange={(v) => set("cluster", v)} />Redis Cluster</label>
      {!!settings.tls && <FormField label="CA certificate" optional>{(control) => <Textarea {...control} rows={3} value={text("ca_certificate")} onChange={(e) => set("ca_certificate", e.target.value)} />}</FormField>}
    </>
  );
}

function SecretDialog({ secret, onClose }: { secret: string; onClose: () => void }) {
  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="max-w-xl">
        <DialogHeader>
          <DialogTitle>Copy the secret now</DialogTitle>
          <DialogDescription>It is shown only once. Both sides sign with it.</DialogDescription>
        </DialogHeader>
        <DialogBody className="space-y-4">
          <CodeBlock title="Secret" code={secret} />
          <p className="text-ui text-muted-foreground">X-Signature is sha256= and the HMAC-SHA256 of the X-Timestamp header, a dot, and the body exactly as it was sent.</p>
          <CodeBlock title="Your answer, at once or later" code={`POST ${window.location.origin}/api/v1/public/erasure-answers/<answer_id>\n{"status": "erased", "proof": "what was deleted, without the person"}\n\nstatus: erased, not_found, accepted (you answer later) or failed`} />
        </DialogBody>
        <DialogFooter><Button onClick={onClose}>I have copied it</Button></DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

/** How a person is erased in one place. */
export function PlaceSetup({ place, onClose }: { place: Place; onClose: () => void }) {
  const now = useQuery({ queryKey: ["platform", "privacy", "places", place.privacy_place_id, "setup"], queryFn: () => get<Setup>(`/privacy/places/${place.privacy_place_id}/setup`), gcTime: 0 });
  const sources = useQuery({ queryKey: ["platform", "privacy", "source-names"], queryFn: () => fetchAll<SourceRow>("/sources", "sources") });
  const failed = now.error || sources.error;
  if (!now.data || !sources.data)
    return (
      <FormDialog title={`Set up ${place.name}`} description="Loading" submit="Save" busy={false} valid={false} onClose={onClose} onSubmit={() => {}}>
        {failed ? <InlineAlert tone="error">This could not be loaded. Close it and try again.</InlineAlert> : <Skeleton className="h-40 w-full" />}
      </FormDialog>
    );
  return <SetupForm place={place} now={now.data} sources={sources.data} onClose={onClose} />;
}

function SetupForm({ place, now, sources, onClose }: { place: Place; now: Setup; sources: SourceRow[]; onClose: () => void }) {
  const [way, setWay] = useState<Way>(now.way);
  const [source, setSource] = useState(now.setup.source_id ?? "");
  const [username, setUsername] = useState(now.setup.username ?? "");
  const [password, setPassword] = useState("");
  const [items, setItems] = useState<Item[]>(now.setup.items?.length ? now.setup.items : [{ name: "" }]);
  const [settings, setSettings] = useState<Settings>(now.setup.settings ?? {});
  const [url, setUrl] = useState(now.setup.url ?? "");
  const [days, setDays] = useState(now.setup.deadline_days ? String(now.setup.deadline_days) : "");
  const [secret, setSecret] = useState<string | null>(null);
  const send = useSend<{ secret: string | null }>("Saved");
  const redis = way === "redis" || way === "feast";
  const app = isApp(way) ? way : null;
  const change = (next: Way) => {
    setWay(next);
    if (next === "salesforce" && !items.some((i) => i.name.trim())) setItems(SALESFORCE);
    setPassword("");
  };
  const hasLogin = now.has_login && now.way === way;
  const needsSource = way === "database" || way === "kafka";
  const named = items.filter((i) => i.name.trim());
  const body = {
    way,
    source_id: (needsSource || way === "task") && source && source !== "none" ? source : null,
    username: needsSource ? username.trim() || null : null,
    password: (needsSource || redis || app) && password ? password : null,
    items: way === "webhook" || way === "ask" || (app && app !== "salesforce") ? [] : named.map((i) => ({
      name: i.name.trim(), schema: ["database", "task"].includes(way) ? i.schema?.trim() || null : null, column: ITEMS[way]?.column ? i.column?.trim() || null : null,
      type: way === "redis" ? i.type ?? "key" : null, in_value: way === "kafka" && !!i.in_value,
    })),
    settings: app ? appSettings(app, settings) : redis ? Object.fromEntries(Object.entries(settings).filter(([k, v]) => v !== "" && (k !== "project" || way === "feast"))) : {},
    url: way === "webhook" ? url.trim() : null,
    deadline_days: way !== "ask" && days ? Number(days) : null,
  };
  const valid = app
    ? appReady(app, settings, password, hasLogin) && (app !== "salesforce" || (named.length > 0 && named.every((i) => !!i.column?.trim())))
    : way === "ask" || (way === "webhook" ? url.startsWith("https://") : named.length > 0 && (!needsSource || !!source) && (!redis || !!settings.host) && (way !== "database" || (!!username.trim() && (!!password || hasLogin))));
  if (secret) return <SecretDialog secret={secret} onClose={onClose} />;
  return (
    <FormDialog
      title={`Set up ${place.name}`}
      description="It applies to erasures that start from now on."
      submit="Save"
      busy={send.isPending}
      valid={valid && (!days || (/^\d+$/.test(days) && Number(days) >= 1 && Number(days) <= 365))}
      onClose={onClose}
      onSubmit={() => send.mutate({ method: "put", path: `/privacy/places/${place.privacy_place_id}/setup`, body }, { onSuccess: (r) => (r.secret ? setSecret(r.secret) : onClose()) })}
    >
      <FormField label="How a person is erased" hint={ABOUT[way]}>{(control) => <Pick {...control} value={way} onChange={(w) => change(w as Way)} options={Object.entries(WAY)} />}</FormField>
      {way === "ask" && <NoWay />}
      {app && <AppLogin way={app} settings={settings} hasLogin={hasLogin} secret={password} onSecret={setPassword} onChange={setSettings} />}
      {(needsSource || way === "task") && (
        <FormField label="Source" required={needsSource} optional={!needsSource} hint={way === "task" ? "With a source we look ourselves afterwards, with the login that reads it." : undefined}>
          {(control) => <Pick {...control} value={source} onChange={setSource} placeholder="Choose a source" options={[...(way === "task" ? [["none", "None, only the owner's word"] as [string, string]] : []), ...sources.map((s) => [s.source_id, s.source_name] as [string, string])]} />}
        </FormField>
      )}
      {needsSource && (
        <FieldGrid>
          <FormField label="User name" required={way === "database"} optional={way !== "database"} hint={way === "database" ? "An account of its own with the right to delete, not the one that reads the source." : "Leave both empty to use the login of the source. It must be allowed to write."}>
            {(control) => <Input {...control} autoComplete="off" value={username} onChange={(e) => setUsername(e.target.value)} />}
          </FormField>
          <FormField label="Password" required={way === "database" && !hasLogin} hint={hasLogin ? "Leave empty to keep the stored one." : undefined}>
            {(control) => <Input {...control} type="password" autoComplete="new-password" value={password} onChange={(e) => setPassword(e.target.value)} />}
          </FormField>
        </FieldGrid>
      )}
      {redis && <RedisLogin settings={settings} hasLogin={hasLogin} feast={way === "feast"} password={password} onPassword={setPassword} onChange={setSettings} />}
      {way === "webhook" && (
        <FormField label="Address" required hint="It must start with https:// and must not be in a private network.">
          {(control) => <Input {...control} placeholder="https://" value={url} onChange={(e) => setUrl(e.target.value)} maxLength={1024} />}
        </FormField>
      )}
      <Items way={way} items={items} onChange={setItems} />
      {way !== "ask" && (
        <FormField label="Days until it must be done" optional hint="Empty: the day on which the whole erasure is due. After it an alert is raised.">
          {(control) => <Input {...control} inputMode="numeric" value={days} onChange={(e) => setDays(e.target.value)} />}
        </FormField>
      )}
    </FormDialog>
  );
}
