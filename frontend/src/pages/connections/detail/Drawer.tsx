import type { ReactNode } from "react";
import { Sheet, SheetBody, SheetContent, SheetDescription, SheetHeader, SheetTitle } from "@/components/ui/sheet";

/** Right-hand drawer: long content opens here instead of lengthening the page. */
export function Drawer({
  open,
  onClose,
  title,
  description,
  children,
}: {
  open: boolean;
  onClose: () => void;
  title: ReactNode;
  description?: ReactNode;
  children: ReactNode;
}) {
  return (
    <Sheet open={open} onOpenChange={(o) => !o && onClose()}>
      <SheetContent side="right" className="w-[min(35rem,100vw)]" {...(description ? {} : { "aria-describedby": undefined })}>
        <SheetHeader className="border-b border-border-subtle">
          <SheetTitle className="[overflow-wrap:anywhere]">{title}</SheetTitle>
          {description && <SheetDescription>{description}</SheetDescription>}
        </SheetHeader>
        <SheetBody className="relative space-y-4 py-4">{children}</SheetBody>
      </SheetContent>
    </Sheet>
  );
}
