import { useState } from "react";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { FieldGrid, FormField } from "@/pages/connectors/components/FormField";
import { ListField } from "../components/ListField";
import { splitList } from "../labels";
import { amount, useSaveTeam, type Team } from "./watch";

const text = (n: number | null | undefined) => n?.toString() ?? "";

/** Mount it only while it is open. */
export function TeamDialog({ team, onClose }: { team?: Team; onClose: () => void }) {
  const save = useSaveTeam(team?.cost_team_id);
  const [f, setF] = useState({
    name: team?.name ?? "", members: (team?.members ?? []).join("\n"), daily: text(team?.daily_usd), monthly: text(team?.monthly_usd),
    warn: text(team?.warn_percent ?? 80), jump: text(team ? team.jump_factor : 3),
  });
  const set = (change: Partial<typeof f>) => setF({ ...f, ...change });
  const daily = amount(f.daily), monthly = amount(f.monthly), jump = amount(f.jump);
  const warnOk = /^\d+$/.test(f.warn) && Number(f.warn) >= 1 && Number(f.warn) <= 100;
  const jumpOk = jump === null || (jump !== undefined && jump >= 1.1 && jump <= 100);
  const members = splitList(f.members);
  const complete = f.name.trim() && members.length > 0 && daily !== undefined && monthly !== undefined && warnOk && jumpOk;
  const money = (value: number | null | undefined) => (value === undefined ? "Enter a number above 0" : undefined);

  return (
    <Dialog open onOpenChange={(open) => !open && !save.isPending && onClose()}>
      <DialogContent className="max-w-lg">
        <DialogHeader>
          <DialogTitle>{team ? "Change the team" : "Add a team"}</DialogTitle>
          <DialogDescription>A team's budget raises alerts and stops nothing. To refuse queries, add a cost rule with a shared budget.</DialogDescription>
        </DialogHeader>
        <form
          className="contents"
          onSubmit={(e) => {
            e.preventDefault();
            if (complete)
              save.mutate(
                { name: f.name.trim(), members, daily_usd: daily, monthly_usd: monthly, warn_percent: Number(f.warn), jump_factor: jump ?? null },
                { onSuccess: () => { notify.success("Team saved"); onClose(); } },
              );
          }}
        >
          <DialogBody className="space-y-4">
            {save.isError && <InlineAlert tone="error" title="Couldn't save the team">{formatApiDetail(save.error)}</InlineAlert>}
            <FormField label="Name" required>
              {(control) => <Input {...control} value={f.name} onChange={(e) => set({ name: e.target.value })} maxLength={255} />}
            </FormField>
            <ListField
              label="Who belongs to it"
              required
              value={f.members}
              onChange={(value) => set({ members: value })}
              placeholder={"anna@example.com\nrole:analyst\ntag:marketing*\nagent:weekly-report"}
              hint="One per line: a user name of the warehouse, agent:name or user:ID at the SQL gateway, or role:, tag: and warehouse: from the imported history. A * stands for any text. A query that fits two teams counts for both."
            />
            <FieldGrid>
              <FormField label="Budget per day (USD)" optional error={money(daily)}>
                {(control) => <Input {...control} inputMode="decimal" value={f.daily} onChange={(e) => set({ daily: e.target.value })} />}
              </FormField>
              <FormField label="Budget per month (USD)" optional error={money(monthly)}>
                {(control) => <Input {...control} inputMode="decimal" value={f.monthly} onChange={(e) => set({ monthly: e.target.value })} />}
              </FormField>
              <FormField label="Warn at (% of a budget)" error={warnOk ? undefined : "Enter 1 to 100"}>
                {(control) => <Input {...control} inputMode="numeric" value={f.warn} onChange={(e) => set({ warn: e.target.value })} />}
              </FormField>
              <FormField label="Alert when a day costs this many times the usual" optional hint="Compared with the days with queries in the last two weeks. It needs five of them." error={jumpOk ? undefined : "Enter 1.1 to 100"}>
                {(control) => <Input {...control} inputMode="decimal" value={f.jump} onChange={(e) => set({ jump: e.target.value })} />}
              </FormField>
            </FieldGrid>
          </DialogBody>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose} disabled={save.isPending}>Cancel</Button>
            <Button type="submit" loading={save.isPending} disabled={!complete}>Save</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
