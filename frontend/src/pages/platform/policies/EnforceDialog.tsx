import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { Subject } from "../components/Subject";
import type { PolicyInput } from "../types";
import { enforceEffect, enginesText, tablesText, toolsText } from "./describe";

interface EnforceDialogProps {
  /** The rule as it will be enforced. Null keeps the dialog closed. */
  policy: PolicyInput | null;
  /** It is enforced already, and this changes it. */
  changing?: boolean;
  loading: boolean;
  onClose: () => void;
  onConfirm: () => Promise<unknown>;
}

export function EnforceDialog({ policy, changing, loading, onClose, onConfirm }: EnforceDialogProps) {
  return (
    <ConfirmDialog
      open={!!policy}
      onOpenChange={(open) => !open && onClose()}
      title={changing ? `Change ${policy?.name} while it is enforced?` : `Enforce ${policy?.name}?`}
      description="This starts to act on real queries and agents within a minute or so. You can go back to watching at any time."
      confirmLabel={changing ? "Save and enforce" : "Enforce"}
      loading={loading}
      onConfirm={onConfirm}
    >
      {policy && (
        <div className="space-y-3 text-ui">
          <ul className="list-disc space-y-1 pl-5">{enforceEffect(policy).map((text) => <li key={text}>{text}</li>)}</ul>
          <p className="break-words text-muted-foreground">
            It covers: {policy.scope.subjects.map((s, i) => <span key={s}>{i > 0 && ", "}<Subject value={s} /></span>)}. {tablesText(policy.scope)}
            {policy.module !== "cost" && `. ${toolsText(policy.scope)}`}. {enginesText(policy.scope)}.
          </p>
        </div>
      )}
    </ConfirmDialog>
  );
}
