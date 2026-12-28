import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { KeyRound, Plus } from "lucide-react";
import { loadFailed } from "@/lib/query-client";
import { Button } from "@/components/ui/button";
import { Checkbox } from "./Tick";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { ErrorState } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { KeyValue } from "@/components/ui/key-value";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { Skeleton } from "@/components/ui/skeleton";
import { StatusBadge } from "@/components/ui/status-badge";
import { Textarea } from "@/components/ui/textarea";
import { FormField } from "@/pages/connectors/components/FormField";
import { get, useCan } from "../api";
import { count, sentence } from "../labels";
import { EncryptedTables } from "./EncryptedTables";
import { FormDialog, Pick } from "./FormDialog";
import { KeyReaders } from "./KeyReaders";
import { useSend } from "./api-more";

interface Key {
  key_reference_id: string;
  name: string;
  provider: string;
  address: string;
  region: string;
  country: string | null;
  proven: boolean;
  state: string;
  reason: string | null;
  checked_at: string | null;
  in_use: boolean;
  wrapped_at: string | null;
  moving: boolean;
}
interface Keys {
  keys: Key[];
  people: { people: number; destroyed: number };
  external_id: string;
  providers: { provider: string; label: string; fields: string[] }[];
}

const ADDRESS: Record<string, string> = {
  aws_kms: "arn:aws:kms:ap-south-1:111122223333:key/...",
  azure_kv: "https://name.vault.azure.net/keys/name",
  gcp_kms: "projects/name/locations/asia-south1/keyRings/name/cryptoKeys/name",
  vault: "https://vault.example.com/v1/transit/keys/name",
};
/** The address of these does not say where the key is. */
const ASKS_REGION = ["azure_kv", "vault"];
const FIELD: Record<string, string> = { role_arn: "Role ARN", service_account_json: "Service account (JSON)" };

function LoginFields({ fields, login, onChange }: { fields: string[]; login: Record<string, string>; onChange: (l: Record<string, string>) => void }) {
  return fields.map((f) => (
    <FormField key={f} label={FIELD[f] ?? sentence(f)}>
      {(control) =>
        f === "service_account_json" ? (
          <Textarea {...control} rows={4} value={login[f] ?? ""} onChange={(e) => onChange({ ...login, [f]: e.target.value })} />
        ) : (
          <Input {...control} type={/secret|token/.test(f) ? "password" : "text"} autoComplete="new-password" value={login[f] ?? ""} onChange={(e) => onChange({ ...login, [f]: e.target.value })} />
        )
      }
    </FormField>
  ));
}

function UseKey({ data, onClose }: { data: Keys; onClose: () => void }) {
  const [provider, setProvider] = useState("aws_kms");
  const [name, setName] = useState("");
  const [address, setAddress] = useState("");
  const [region, setRegion] = useState("");
  const [login, setLogin] = useState<Record<string, string>>({});
  const [sure, setSure] = useState(false);
  const send = useSend("Your key is in use. What is stored moves to it now");
  const asksRegion = ASKS_REGION.includes(provider);
  return (
    <FormDialog
      title="Use a key of your own"
      description="We try the key first. Then every stored login of yours, and the keys of your people, are encrypted in a way that needs it."
      submit="Try it and use it"
      busy={send.isPending}
      valid={!!name.trim() && address.trim().length > 2 && sure && (!asksRegion || !!region.trim())}
      onClose={onClose}
      onSubmit={() =>
        send.mutate(
          { path: "/privacy/keys", body: { name: name.trim(), provider, address: address.trim(), region: asksRegion ? region.trim() : null, login: Object.fromEntries(Object.entries(login).filter(([, v]) => v)), confirm: "I hold this key" } },
          { onSuccess: onClose },
        )
      }
    >
      <InlineAlert tone="warning">
        If the key is deleted, or its rights are taken away for good, nobody can read the stored logins and the encrypted columns again. We cannot either.
      </InlineAlert>
      <FormField label="Where the key is">
        {(control) => <Pick {...control} value={provider} onChange={(p) => { setProvider(p); setLogin({}); }} options={data.providers.map((p) => [p.provider, p.label])} />}
      </FormField>
      <FormField label="Name" required>{(control) => <Input {...control} value={name} onChange={(e) => setName(e.target.value)} maxLength={255} />}</FormField>
      <FormField label="Address of the key" required>{(control) => <Input {...control} value={address} onChange={(e) => setAddress(e.target.value)} placeholder={ADDRESS[provider]} maxLength={1024} />}</FormField>
      {asksRegion && (
        <FormField label="Region" required hint="The address does not say it, so the console shows it as your statement.">
          {(control) => <Input {...control} value={region} onChange={(e) => setRegion(e.target.value)} maxLength={60} />}
        </FormField>
      )}
      <LoginFields fields={data.providers.find((p) => p.provider === provider)?.fields ?? []} login={login} onChange={setLogin} />
      {provider === "aws_kms" && <p className="text-xs text-muted-foreground">For a role, allow this external id: <span className="font-mono">{data.external_id}</span></p>}
      <Checkbox checked={sure} onChange={setSure}>I hold this key, and I know that without it the data cannot be read again.</Checkbox>
    </FormDialog>
  );
}

function ChangeLogin({ item, fields, onClose }: { item: Key; fields: string[]; onClose: () => void }) {
  const [login, setLogin] = useState<Record<string, string>>({});
  const send = useSend("Login changed");
  return (
    <FormDialog
      title={`Another login for ${item.name}`}
      description="It is saved only if it can open what the key protects."
      submit="Try it and save"
      busy={send.isPending}
      valid={Object.values(login).some(Boolean)}
      onClose={onClose}
      onSubmit={() => send.mutate({ method: "put", path: `/privacy/keys/${item.key_reference_id}/login`, body: { login } }, { onSuccess: onClose })}
    >
      <LoginFields fields={fields} login={login} onChange={setLogin} />
    </FormDialog>
  );
}

function KeyCard({ item, data, canApprove }: { item: Key; data: Keys; canApprove: boolean }) {
  const [asking, setAsking] = useState<"rotate" | "stop" | "login" | null>(null);
  const check = useSend("Checked");
  const change = useSend("");
  const provider = data.providers.find((p) => p.provider === item.provider);
  const works = item.state === "working";
  const forbidden = item.state === "forbidden";
  return (
    <div className="space-y-4">
      {forbidden && <InlineAlert tone="error" title="This key is not allowed any more">{item.reason}. Everything that needs it stands still. Use another key: what is stored moves to it, and then work goes on.</InlineAlert>}
      {!works && !forbidden && <InlineAlert tone="error" title="The key cannot be used">{item.reason ?? "The key service refuses it"}. Everything that needs it stands still until it works again.</InlineAlert>}
      {item.moving && <InlineAlert tone="info">Stored logins and people's keys are moving to this key. This goes on by itself.</InlineAlert>}
      <KeyValue
        items={[
          { label: "Status", value: <StatusBadge kind={works ? "healthy" : "failed"} label={works ? (item.in_use ? "In use" : "Works") : { forbidden: "Not allowed", unreachable: "No answer" }[item.state] ?? "Withdrawn"} size="sm" /> },
          { label: "Where", value: provider?.label ?? item.provider },
          { label: "Region", value: `${item.region}${item.country ? ` (${item.country})` : ""}${item.proven ? "" : ", as you stated"}` },
          { label: "Last checked", value: <RelativeTime date={item.checked_at} fallback="Never" /> },
          { label: "Key renewed", value: <RelativeTime date={item.wrapped_at} fallback="Never" /> },
          { label: "Address", value: <span className="break-all font-mono text-xs">{item.address}</span>, span: "full" },
        ]}
      />
      <div className="flex flex-wrap gap-2">
        <Button size="sm" variant="outline" loading={check.isPending} onClick={() => check.mutate({ path: `/privacy/keys/${item.key_reference_id}/check` })}>Check now</Button>
        {canApprove && <Button size="sm" variant="outline" onClick={() => setAsking("login")}>Change login</Button>}
        {canApprove && item.in_use && <Button size="sm" variant="outline" disabled={!works || item.moving} onClick={() => setAsking("rotate")}>Renew</Button>}
        {canApprove && item.in_use && <Button size="sm" variant="outline" disabled={!(works || forbidden) || item.moving} onClick={() => setAsking("stop")}>Stop using it</Button>}
      </div>
      {asking === "login" && <ChangeLogin item={item} fields={provider?.fields ?? []} onClose={() => setAsking(null)} />}
      <ConfirmDialog
        open={asking === "rotate" || asking === "stop"}
        onOpenChange={(open) => !open && setAsking(null)}
        title={asking === "stop" ? "Stop using your own key?" : "Renew the key?"}
        description={
          asking === "stop"
            ? "Everything stored is opened with your key once more and then encrypted with the key of this installation. Do not delete your key before that has finished."
            : "A new data key is made and wrapped with the newest version of your key. Everything stored moves to it in the background. Keep the old version of your key until that has finished."
        }
        confirmLabel={asking === "stop" ? "Stop using it" : "Renew"}
        loading={change.isPending}
        onConfirm={() => change.mutateAsync({ path: asking === "stop" ? "/privacy/keys/stop" : `/privacy/keys/${item.key_reference_id}/rotate` })}
      />
    </div>
  );
}

export function KeysTab() {
  const canApprove = useCan("privacy:approve");
  const [adding, setAdding] = useState(false);
  const query = useQuery({
    queryKey: ["platform", "privacy", "keys"],
    queryFn: () => get<Keys>("/privacy/keys"),
    refetchInterval: (q) => (q.state.data?.keys.some((k) => k.moving) ? 5_000 : 60_000),
  });
  const data = query.data;
  return (
    <div className="space-y-6">
      <Section
        variant="panel"
        title="Your own key"
        description="By default a key of this installation protects your stored logins. With a key of your own, you can take that away at any time."
        actions={canApprove && data && <Button size="sm" variant="outline" disabled={data.keys.some((k) => k.moving)} onClick={() => setAdding(true)}><Plus />{data.keys.some((k) => k.in_use) ? "Use another key" : "Use a key of your own"}</Button>}
      >
        {loadFailed(query) ? (
          <ErrorState variant="plain" size="sm" error={query.error} title="Couldn't load the keys" onRetry={() => query.refetch()} />
        ) : !data ? (
          <Skeleton className="h-24 w-full" />
        ) : data.keys.length ? (
          <div className="space-y-8">{data.keys.map((k) => <KeyCard key={k.key_reference_id} item={k} data={data} canApprove={canApprove} />)}</div>
        ) : (
          <p className="flex items-center gap-2 text-ui text-muted-foreground"><KeyRound className="size-4" />No key of your own is in use.</p>
        )}
      </Section>
      <EncryptedTables />
      {!!data && data.people.people + data.people.destroyed > 0 && (
        <p className="text-ui text-muted-foreground">
          {count(data.people.people, "person", "people")} {data.people.people === 1 ? "has" : "have"} a key, and {count(data.people.destroyed, "key")} {data.people.destroyed === 1 ? "was" : "were"} destroyed by erasures.
        </p>
      )}
      <KeyReaders />
      {adding && data && <UseKey data={data} onClose={() => setAdding(false)} />}
    </div>
  );
}
