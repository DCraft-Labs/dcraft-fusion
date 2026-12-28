import { useState } from "react";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { FieldGrid, FormField } from "@/pages/connectors/components/FormField";
import { ListField } from "../components/ListField";
import { splitList } from "../labels";
import type { Mode } from "../types";
import { GB } from "../policies/describe";
import { engineLabel, type HistoryEngine } from "./api";
import { amount, useSaveLogin, type WatchedLogin } from "./watch";
import { WarehouseLimits } from "./WarehouseLimits";

const MODES: [Mode, string][] = [["off", "Off"], ["watch", "Only watch"], ["enforce", "Stop them"]];

/** What the vendor's own behaviour means for the guard. */
const FACTS: Record<HistoryEngine, string[]> = {
  snowflake: [
    "Snowflake shows only warehouses on which this login has the MONITOR or OPERATE right. To stop queries it needs OPERATE.",
    "While some warehouse has work, each look runs a small query on the login's own warehouse. That keeps it running and costs credits.",
  ],
  databricks: [
    "Databricks documents stopping by API only for queries that were started by its API. We check after each request and raise an alert when a query goes on.",
    "Only warehouses on which this login has CAN VIEW or more are seen.",
  ],
  bigquery: [
    "A query that is stopped can still be billed in full. A limit on bytes billed, which refuses the query before it starts, is better. See the commands.",
    "To see and stop jobs of others the login needs bigquery.jobs.listAll and bigquery.jobs.update.",
  ],
  redshift: ["Only a superuser, or a user with SYSLOG ACCESS UNRESTRICTED and the role sys:operator, sees and stops queries of others.", "A stopped query saves work, not money: a cluster costs the same by the hour."],
  redshift_serverless: ["Only a superuser, or a user with SYSLOG ACCESS UNRESTRICTED and the role sys:operator, sees and stops queries of others.", "Each look runs a small query on the workgroup. While nothing else runs, that keeps it awake and is billed for at least a minute. Look less often, or use a usage limit."],
  trino: ["The person sees the reason as the error of the query. The login must be allowed to view and kill queries of others."],
};

/** Mount it only while it is open. */
export function GuardDialog({ login, onClose }: { login: WatchedLogin; onClose: () => void }) {
  const save = useSaveLogin();
  const l = login.guard_limits;
  const [f, setF] = useState({
    mode: login.guard_mode, seconds: String(login.guard_every_seconds), minutes: l.max_minutes?.toString() ?? "", gb: l.max_bytes ? String(l.max_bytes / GB) : "",
    usd: l.max_usd?.toString() ?? "", daily: l.daily_usd_per_user?.toString() ?? "", writes: l.include_writes, exempt: l.exempt_users.join("\n"),
  });
  const set = (change: Partial<typeof f>) => setF({ ...f, ...change });
  const n = { minutes: amount(f.minutes), gb: amount(f.gb), usd: amount(f.usd), daily: amount(f.daily) };
  const seconds = /^\d+$/.test(f.seconds) && Number(f.seconds) >= 5 && Number(f.seconds) <= 600;
  const numbersOk = seconds && Object.values(n).every((v) => v !== undefined);
  const noLimit = f.mode !== "off" && Object.values(n).every((v) => v === null);
  const wrong = (v: number | null | undefined) => (v === undefined ? "Enter a number above 0" : undefined);

  const submit = () =>
    save.mutate(
      {
        login,
        change: {
          guard_mode: f.mode,
          guard_every_seconds: Number(f.seconds),
          guard_limits: {
            max_minutes: n.minutes ?? null, max_bytes: n.gb ? Math.max(1, Math.round(n.gb * GB)) : null, max_usd: n.usd ?? null,
            daily_usd_per_user: n.daily ?? null, include_writes: f.writes, exempt_users: splitList(f.exempt),
          },
        },
      },
      {
        onSuccess: ({ data }) => {
          if (data.notes.length && f.mode !== "off") notify.warning("Saved, but not every limit can work", { description: data.notes.join(" ") });
          else notify.success("Saved");
          onClose();
        },
      },
    );

  return (
    <Dialog open onOpenChange={(open) => !open && !save.isPending && onClose()}>
      <DialogContent className="max-w-xl">
        <DialogHeader>
          <DialogTitle>Running queries on {login.name}</DialogTitle>
          <DialogDescription>For queries that go to {engineLabel(login.engine)} directly, past the SQL gateway.</DialogDescription>
        </DialogHeader>
        <form
          className="contents"
          onSubmit={(e) => {
            e.preventDefault();
            if (numbersOk && !noLimit) submit();
          }}
        >
          <DialogBody className="space-y-4">
            <InlineAlert tone="info" title="It cannot refuse a query before it starts">
              A query over a limit runs until the next look and a little longer, and that time costs money. Everything a person can do on the warehouse itself is safer; the commands are at the end.
            </InlineAlert>
            <FieldGrid>
              <FormField label="Queries over a limit">
                {(control) => (
                  <Select value={f.mode} onValueChange={(v) => set({ mode: v as Mode })}>
                    <SelectTrigger {...control}><SelectValue /></SelectTrigger>
                    <SelectContent>{MODES.map(([id, label]) => <SelectItem key={id} value={id}>{label}</SelectItem>)}</SelectContent>
                  </Select>
                )}
              </FormField>
              <FormField label="Look every (seconds)" error={seconds ? undefined : "Enter 5 to 600"}>
                {(control) => <Input {...control} inputMode="numeric" value={f.seconds} onChange={(e) => set({ seconds: e.target.value })} />}
              </FormField>
              <FormField label="Longest time (minutes)" optional error={wrong(n.minutes)}>
                {(control) => <Input {...control} inputMode="decimal" value={f.minutes} onChange={(e) => set({ minutes: e.target.value })} />}
              </FormField>
              <FormField label="Most data read (GB)" optional error={wrong(n.gb)}>
                {(control) => <Input {...control} inputMode="decimal" value={f.gb} onChange={(e) => set({ gb: e.target.value })} />}
              </FormField>
              <FormField label="Most cost of one query (USD)" optional hint="An estimate from your prices. Queries that share a warehouse share its cost." error={wrong(n.usd)}>
                {(control) => <Input {...control} inputMode="decimal" value={f.usd} onChange={(e) => set({ usd: e.target.value })} />}
              </FormField>
              <FormField label="Budget per person and day (USD)" optional hint="What was used earlier today comes from the imported history, which is late." error={wrong(n.daily)}>
                {(control) => <Input {...control} inputMode="decimal" value={f.daily} onChange={(e) => set({ daily: e.target.value })} />}
              </FormField>
            </FieldGrid>
            {noLimit && <InlineAlert tone="error">Set at least one limit.</InlineAlert>}
            <div className="flex items-start gap-3">
              <Switch id="guard-writes" checked={f.writes} onCheckedChange={(writes) => set({ writes })} />
              <div>
                <Label htmlFor="guard-writes">Also stop queries that change data</Label>
                <p className="text-xs text-muted-foreground">This includes loads by pipelines. Stopping one can leave work half done.</p>
              </div>
            </div>
            <ListField label="Never stop queries of" optional value={f.exempt} onChange={(exempt) => set({ exempt })} hint="User names of the warehouse, one per line." />
            <ul className="list-disc space-y-1 pl-5 text-xs text-muted-foreground">{FACTS[login.engine].map((t) => <li key={t}>{t}</li>)}</ul>
            <WarehouseLimits id={login.destination_id} />
          </DialogBody>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose} disabled={save.isPending}>Cancel</Button>
            <Button type="submit" loading={save.isPending} disabled={!numbersOk || noLimit}>Save</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
