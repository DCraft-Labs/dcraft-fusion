import type { ReactNode } from "react";
import { Check } from "lucide-react";
import { cn } from "@/lib/utils";
import { Progress } from "./progress";

export interface StepperStep {
  id: string;
  label: string;
  /** Short hint under the label on wide screens. */
  description?: ReactNode;
  /** Marks a completed step as having a problem (validation error). */
  error?: boolean;
}

interface StepperProps {
  steps: StepperStep[];
  /** Zero-based index of the current step. */
  current: number;
  /** Lets users jump back to a completed step. Omit to make steps non-interactive. */
  onStepClick?: (index: number) => void;
  className?: string;
}

/**
 * Wizard stepper. >=768px: horizontal numbered steps joined by hairlines.
 * <768px: "Step 2 of 5 — Name" with a progress bar.
 */
export function Stepper({ steps, current, onStepClick, className }: StepperProps) {
  const total = steps.length;
  const idx = Math.min(Math.max(current, 0), total - 1);
  const step = steps[idx];

  return (
    <nav aria-label="Progress" className={cn("min-w-0", className)}>
      <div className="md:hidden">
        <div className="flex items-baseline justify-between gap-3">
          <p className="min-w-0 truncate text-sm font-semibold text-foreground">
            <span className="num font-normal text-muted-foreground">
              Step {idx + 1} of {total}
            </span>
            <span className="text-muted-foreground"> — </span>
            {step?.label}
          </p>
        </div>
        <Progress value={((idx + 1) / total) * 100} size="sm" className="mt-2.5" label={`Step ${idx + 1} of ${total}`} />
      </div>

      <ol className="hidden items-start md:flex">
        {steps.map((s, i) => {
          const state = i < idx ? "complete" : i === idx ? "current" : "upcoming";
          const clickable = Boolean(onStepClick) && i < idx;
          const marker = (
            <span
              className={cn(
                "num flex size-6 shrink-0 items-center justify-center rounded-full border text-xs font-semibold transition-colors duration-150",
                state === "complete" && !s.error && "border-transparent bg-primary/16 text-accent-text",
                state === "complete" && s.error && "border-[var(--status-failed-line)] bg-[var(--status-failed-soft)] text-[var(--status-failed)]",
                state === "current" && "border-transparent bg-accent-solid text-primary-foreground",
                state === "upcoming" && "border-border-strong text-muted-foreground",
              )}
            >
              {state === "complete" && !s.error ? <Check className="size-3.5" strokeWidth={2.5} /> : i + 1}
            </span>
          );
          const text = (
            /* Long wizards: below xl only the current step keeps its visible label. */
            <span className={cn("min-w-0 text-left", total >= 5 && state !== "current" && "max-xl:sr-only")}>
              <span
                className={cn(
                  "block truncate text-ui font-medium",
                  state === "upcoming" ? "text-muted-foreground" : "text-foreground",
                )}
              >
                {s.label}
              </span>
              {s.description && (
                <span className="mt-0.5 hidden truncate text-xs text-muted-foreground lg:block">{s.description}</span>
              )}
            </span>
          );
          return (
            <li key={s.id} className={cn("flex min-w-0 items-start", i < total - 1 && "flex-1")}>
              {clickable ? (
                <button
                  type="button"
                  onClick={() => onStepClick?.(i)}
                  className="group flex min-w-0 items-start gap-2.5 rounded-md text-left outline-offset-4"
                >
                  {marker}
                  <span className="min-w-0 pt-0.5 group-hover:[&>span>span:first-child]:underline">{text}</span>
                </button>
              ) : (
                <div className="flex min-w-0 items-start gap-2.5" aria-current={state === "current" ? "step" : undefined}>
                  {marker}
                  <span className="min-w-0 pt-0.5">{text}</span>
                </div>
              )}
              {i < total - 1 && (
                <span
                  aria-hidden="true"
                  className={cn(
                    "mx-3 mt-3 h-px min-w-4 flex-1 transition-colors duration-200",
                    i < idx ? "bg-primary/50" : "bg-border-strong",
                  )}
                />
              )}
            </li>
          );
        })}
      </ol>
    </nav>
  );
}
