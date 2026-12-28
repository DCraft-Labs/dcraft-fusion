import { cn } from "@/lib/utils";

/** Shared field chrome for Input, Textarea, SelectTrigger and SearchInput. */
export const fieldClasses = cn(
  "w-full min-w-0 rounded-md border border-input bg-field px-3 text-sm text-foreground",
  "transition-[border-color,box-shadow,background-color] duration-150 ease-out",
  "placeholder:text-muted-foreground hover:border-[color-mix(in_oklab,var(--border-strong),var(--text)_14%)]",
  "focus-visible:border-ring focus-visible:outline-none focus-visible:ring-3 focus-visible:ring-ring/20",
  "disabled:cursor-not-allowed disabled:bg-surface-1 disabled:opacity-60",
  "aria-invalid:border-destructive aria-invalid:focus-visible:ring-destructive/20",
);
