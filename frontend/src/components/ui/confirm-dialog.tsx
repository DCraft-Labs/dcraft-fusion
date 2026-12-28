import { useId, useState, type ReactNode } from "react";
import { useWhenChanged } from "@/hooks/use-when-changed";
import { Button } from "./button";
import { Input } from "./input";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "./dialog";

interface ConfirmDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  title: ReactNode;
  /** What will happen, concretely ("Stops CDC and deletes 3 stream offsets. This can't be undone."). */
  description?: ReactNode;
  /** Extra content between description and actions (impact list, InlineAlert). */
  children?: ReactNode;
  confirmLabel?: string;
  cancelLabel?: string;
  /** Destructive-colour confirm button (default true). */
  destructive?: boolean;
  /** Require typing this exact text (e.g. the resource name) before confirming. */
  confirmText?: string;
  /** For an answer in `children` that is still missing. */
  confirmDisabled?: boolean;
  /** Spinner on the confirm button; keeps the dialog open. */
  loading?: boolean;
  /** Called on confirm. If it returns a promise, the dialog closes when it resolves. */
  onConfirm: () => void | Promise<unknown>;
}

/** Destructive-confirm pattern with optional typed confirmation. Bottom sheet on mobile. */
export function ConfirmDialog({
  open,
  onOpenChange,
  title,
  description,
  children,
  confirmLabel = "Delete",
  cancelLabel = "Cancel",
  destructive = true,
  confirmText,
  confirmDisabled = false,
  loading = false,
  onConfirm,
}: ConfirmDialogProps) {
  const [typed, setTyped] = useState("");
  const [pending, setPending] = useState(false);
  const inputId = useId();

  useWhenChanged([open], () => {
    if (!open) {
      setTyped("");
      setPending(false);
    }
  });

  const busy = loading || pending;
  const blocked = confirmDisabled || (confirmText !== undefined && typed.trim() !== confirmText);

  const handleConfirm = async () => {
    if (blocked || busy) return;
    const result = onConfirm();
    if (result && typeof (result as Promise<unknown>).then === "function") {
      setPending(true);
      try {
        await result;
        onOpenChange(false);
      } catch {
        /* caller surfaces the error; keep the dialog open */
      } finally {
        setPending(false);
      }
    }
  };

  return (
    <Dialog open={open} onOpenChange={(o) => !busy && onOpenChange(o)}>
      <DialogContent className="max-w-md" hideClose={busy}>
        <DialogHeader>
          <DialogTitle>{title}</DialogTitle>
          {description && <DialogDescription>{description}</DialogDescription>}
        </DialogHeader>
        {children}
        {confirmText !== undefined && (
          <div className="space-y-1.5">
            <label htmlFor={inputId} className="block text-ui text-muted-foreground">
              Type <code className="rounded-[4px] bg-surface-3 px-1 py-0.5 font-mono text-xs text-foreground">{confirmText}</code> to confirm
            </label>
            <Input
              id={inputId}
              value={typed}
              onChange={(e) => setTyped(e.target.value)}
              autoComplete="off"
              autoCapitalize="off"
              spellCheck={false}
              className="font-mono"
              onKeyDown={(e) => {
                if (e.key === "Enter") handleConfirm();
              }}
            />
          </div>
        )}
        <DialogFooter>
          <Button variant="outline" onClick={() => onOpenChange(false)} disabled={busy}>
            {cancelLabel}
          </Button>
          <Button
            variant={destructive ? "destructive" : "default"}
            onClick={handleConfirm}
            disabled={blocked}
            loading={busy}
          >
            {confirmLabel}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
