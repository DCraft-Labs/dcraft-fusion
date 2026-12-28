import type { ReactNode } from "react";
import { Button } from "@/components/ui/button";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";

interface FormDialogProps {
  title: string;
  description: string;
  submit: string;
  busy: boolean;
  valid: boolean;
  onSubmit: () => void;
  onClose: () => void;
  children: ReactNode;
}

/** Mount it only while it is open. */
export function FormDialog({ title, description, submit, busy, valid, onSubmit, onClose, children }: FormDialogProps) {
  return (
    <Dialog open onOpenChange={(open) => !open && !busy && onClose()}>
      <DialogContent className="max-w-lg">
        <DialogHeader>
          <DialogTitle>{title}</DialogTitle>
          <DialogDescription>{description}</DialogDescription>
        </DialogHeader>
        <form
          className="contents"
          autoComplete="off"
          onSubmit={(e) => {
            e.preventDefault();
            onSubmit();
          }}
        >
          <DialogBody className="space-y-4">{children}</DialogBody>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose} disabled={busy}>Cancel</Button>
            <Button type="submit" loading={busy} disabled={!valid}>{submit}</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

interface PickProps {
  id?: string;
  value: string;
  onChange: (value: string) => void;
  options: [value: string, label: string][];
  placeholder?: string;
}

export function Pick({ value, onChange, options, placeholder, ...control }: PickProps) {
  return (
    <Select value={value} onValueChange={onChange}>
      <SelectTrigger {...control}><SelectValue placeholder={placeholder} /></SelectTrigger>
      <SelectContent>{options.map(([id, label]) => <SelectItem key={id} value={id}>{label}</SelectItem>)}</SelectContent>
    </Select>
  );
}
