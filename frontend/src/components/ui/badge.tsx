import { cva, type VariantProps } from "class-variance-authority";
import { cn } from "@/lib/utils";

const badgeVariants = cva(
  "inline-flex h-5 max-w-full shrink-0 items-center gap-1 whitespace-nowrap rounded-[5px] border px-1.5 text-xs font-medium leading-none transition-colors [&_svg]:size-3 [&_svg]:shrink-0",
  {
    variants: {
      variant: {
        default: "border-transparent bg-primary/14 text-accent-text",
        secondary: "border-transparent bg-surface-3 text-foreground/85",
        destructive:
          "border-[var(--status-failed-line)] bg-[var(--status-failed-soft)] text-[var(--status-failed)]",
        outline: "border-border-strong bg-transparent text-muted-foreground",
        success:
          "border-[var(--status-healthy-line)] bg-[var(--status-healthy-soft)] text-[var(--status-healthy)]",
        warning:
          "border-[var(--status-lagging-line)] bg-[var(--status-lagging-soft)] text-[var(--status-lagging)]",
        info: "border-[var(--status-initial-line)] bg-[var(--status-initial-soft)] text-[var(--status-initial)]",
        mono: "border-border bg-surface-1 font-mono text-[11px] font-normal text-muted-foreground",
      },
    },
    defaultVariants: { variant: "default" },
  },
);

interface BadgeProps extends React.HTMLAttributes<HTMLDivElement>, VariantProps<typeof badgeVariants> {}

function Badge({ className, variant, ...props }: BadgeProps) {
  return <div className={cn(badgeVariants({ variant }), className)} {...props} />;
}

export { Badge };
export type { BadgeProps };
