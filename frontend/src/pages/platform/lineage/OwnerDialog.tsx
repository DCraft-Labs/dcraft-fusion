import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { FormField } from "@/pages/connectors/components/FormField";
import { get } from "../api";
import type { Owner } from "./api";

const NOBODY = "nobody";

/** Names who answers for a table. Mount it only while it is open. */
export function OwnerDialog({ tableRef, owner, onClose }: { tableRef: string; owner: Owner | null; onClose: () => void }) {
  const queryClient = useQueryClient();
  const [chosen, setChosen] = useState(owner?.user_id ?? NOBODY);
  const people = useQuery({
    queryKey: ["platform", "lineage", "people"],
    queryFn: () => get<{ user_id: string; name: string }[]>("/lineage/people"),
  });
  const save = useMutation({
    mutationFn: () => api.put("/lineage/owners", { table_ref: tableRef, user_id: chosen === NOBODY ? null : chosen }),
    onSuccess: () => {
      notify.success(chosen === NOBODY ? `Nobody answers for ${tableRef} now` : `Responsible person of ${tableRef} saved`);
      queryClient.invalidateQueries({ queryKey: ["platform"] });
      onClose();
    },
  });
  const gone = owner && people.data && !people.data.some((p) => p.user_id === owner.user_id);

  return (
    <Dialog open onOpenChange={(open) => !open && !save.isPending && onClose()}>
      <DialogContent className="max-w-md">
        <DialogHeader>
          <DialogTitle className="[overflow-wrap:anywhere]">Who answers for {tableRef}?</DialogTitle>
          <DialogDescription>Alerts, contracts and the rules on waste name this person.</DialogDescription>
        </DialogHeader>
        <form
          className="space-y-4"
          onSubmit={(e) => {
            e.preventDefault();
            save.mutate();
          }}
        >
          {people.isError && <InlineAlert tone="error" title="The people could not be loaded">{formatApiDetail(people.error)}</InlineAlert>}
          {save.isError && <InlineAlert tone="error" title="Couldn't save">{formatApiDetail(save.error)}</InlineAlert>}
          <FormField label="Person">
            {(control) => (
              <Select value={chosen} onValueChange={setChosen} disabled={!people.data}>
                <SelectTrigger {...control}><SelectValue /></SelectTrigger>
                <SelectContent>
                  <SelectItem value={NOBODY}>Nobody</SelectItem>
                  {gone && <SelectItem value={owner.user_id}>{owner.name} (no active account)</SelectItem>}
                  {people.data?.map((p) => <SelectItem key={p.user_id} value={p.user_id}>{p.name}</SelectItem>)}
                </SelectContent>
              </Select>
            )}
          </FormField>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose} disabled={save.isPending}>Cancel</Button>
            <Button type="submit" loading={save.isPending} disabled={!people.data}>Save</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
