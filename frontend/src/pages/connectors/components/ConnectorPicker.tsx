import type { ReactNode } from "react";
import { Check } from "lucide-react";
import { ConnectorIcon } from "@/components/ui/connector-icon";
import { cn } from "@/lib/utils";

export interface PickerOption {
  /** Unique key (connector id). */
  key: string;
  /** connector_type used for the icon and for downstream branching. */
  type: string;
  name: string;
  /** One line under the name. */
  note?: string;
  /** Replaces the logo of the type. */
  icon?: ReactNode;
  disabled?: boolean;
}

interface ConnectorPickerProps {
  options: PickerOption[];
  value: string;
  onChange: (type: string) => void;
  label: string;
}

/** Visual connector chooser: one tile per connector definition, single selection. */
export function ConnectorPicker({ options, value, onChange, label }: ConnectorPickerProps) {
  return (
    <div role="radiogroup" aria-label={label} className="grid grid-cols-1 gap-3 min-[480px]:grid-cols-2 lg:grid-cols-3">
      {options.map((o) => {
        const selected = value === o.type;
        return (
          <button
            key={o.key}
            type="button"
            role="radio"
            aria-checked={selected}
            disabled={o.disabled}
            onClick={() => onChange(o.type)}
            className={cn(
              "group relative flex min-h-[4.5rem] min-w-0 items-center gap-3 rounded-lg border bg-card p-3.5 text-left outline-none",
              "transition-[border-color,background-color,box-shadow] duration-150 ease-out",
              "hover:bg-surface-2 focus-visible:ring-3 focus-visible:ring-ring/30 active:bg-surface-3",
              "disabled:cursor-not-allowed disabled:opacity-50",
              selected ? "border-primary bg-surface-2 ring-1 ring-primary" : "border-border hover:border-border-strong",
            )}
          >
            {o.icon ?? <ConnectorIcon type={o.type} framed size={24} />}
            <span className="min-w-0 flex-1">
              <span className="block break-words text-sm font-medium text-foreground">{o.name}</span>
              {o.note && <span className="mt-0.5 block text-xs text-muted-foreground">{o.note}</span>}
            </span>
            <span
              aria-hidden="true"
              className={cn(
                "flex size-5 shrink-0 items-center justify-center rounded-full border transition-colors duration-150",
                selected ? "border-transparent bg-accent-solid text-white" : "border-border-strong text-transparent",
              )}
            >
              <Check className="size-3" />
            </span>
          </button>
        );
      })}
    </div>
  );
}
