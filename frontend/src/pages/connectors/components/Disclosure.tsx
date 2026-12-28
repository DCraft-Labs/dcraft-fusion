import { useId, useState, type ReactNode } from "react";
import { ChevronRight } from "lucide-react";
import { cn } from "@/lib/utils";

interface DisclosureProps {
  title: ReactNode;
  /** Short summary shown beside the title while collapsed. */
  summary?: ReactNode;
  defaultOpen?: boolean;
  open?: boolean;
  onOpenChange?: (open: boolean) => void;
  children: ReactNode;
  className?: string;
}

/** Progressive-disclosure group: a hairline-divided row that expands inline. */
export function Disclosure({ title, summary, defaultOpen = false, open: controlled, onOpenChange, children, className }: DisclosureProps) {
  const [inner, setInner] = useState(defaultOpen);
  const open = controlled ?? inner;
  const panelId = useId();
  const toggle = () => {
    const next = !open;
    if (controlled === undefined) setInner(next);
    onOpenChange?.(next);
  };
  return (
    <div className={cn("border-t border-border-subtle first:border-t-0", className)}>
      <button
        type="button"
        onClick={toggle}
        aria-expanded={open}
        aria-controls={panelId}
        className="relative flex min-h-11 w-full items-center gap-2 py-2.5 text-left text-sm font-medium text-foreground outline-none hover:text-accent-text focus-visible:ring-3 focus-visible:ring-ring/30 focus-visible:rounded-md"
      >
        <ChevronRight className={cn("size-4 shrink-0 text-muted-foreground transition-transform duration-150 ease-out", open && "rotate-90")} aria-hidden="true" />
        <span className="min-w-0 truncate">{title}</span>
        {summary && !open && <span className="ml-auto min-w-0 truncate text-ui font-normal text-muted-foreground">{summary}</span>}
      </button>
      {open && (
        <div id={panelId} className="space-y-4 pb-4 pl-6">
          {children}
        </div>
      )}
    </div>
  );
}
