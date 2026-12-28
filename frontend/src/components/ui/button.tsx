import * as React from "react";
import { Slot } from "@radix-ui/react-slot";
import { cva, type VariantProps } from "class-variance-authority";
import { Loader2 } from "lucide-react";
import { cn } from "@/lib/utils";

const buttonVariants = cva(
  [
    "relative hit-area inline-flex shrink-0 items-center justify-center gap-1.5 whitespace-nowrap rounded-md font-medium select-none",
    "transition-[background-color,border-color,color,box-shadow,opacity] duration-150 ease-out",
    "active:translate-y-px disabled:pointer-events-none disabled:opacity-45 aria-busy:cursor-progress",
    "aria-invalid:ring-2 aria-invalid:ring-destructive/40",
    "[&_svg]:pointer-events-none [&_svg]:shrink-0 [&_svg:not([class*='size-']):not([class*=' h-']):not([class^='h-'])]:size-4",
  ].join(" "),
  {
    variants: {
      variant: {
        default:
          "bg-accent-solid text-primary-foreground shadow-[inset_0_1px_0_oklch(1_0_0/0.14)] hover:bg-[var(--accent-solid-hover)]",
        destructive:
          "bg-[var(--danger-solid)] text-white shadow-[inset_0_1px_0_oklch(1_0_0/0.12)] hover:bg-[var(--danger-solid-hover)]",
        outline:
          "border border-border-strong bg-transparent text-foreground hover:bg-surface-3 data-[state=open]:bg-surface-3",
        secondary: "bg-surface-3 text-foreground hover:bg-surface-4 data-[state=open]:bg-surface-4",
        ghost:
          "text-muted-foreground hover:bg-surface-3 hover:text-foreground data-[state=open]:bg-surface-3 data-[state=open]:text-foreground",
        subtle: "bg-primary/12 text-accent-text hover:bg-primary/20",
        link: "h-auto px-0 text-accent-text underline-offset-4 hover:underline active:translate-y-0",
        success:
          "bg-[var(--status-healthy-soft)] text-[var(--status-healthy)] hover:bg-[color-mix(in_oklab,var(--status-healthy)_22%,transparent)]",
      },
      size: {
        xs: "h-7 gap-1 rounded-[5px] px-2 text-xs [&_svg:not([class*='size-']):not([class*=' h-']):not([class^='h-'])]:size-3.5",
        sm: "h-8 px-3 text-ui",
        default: "h-9 px-3.5 text-ui pointer-coarse:h-11",
        lg: "h-10 px-5 text-sm pointer-coarse:h-11",
        icon: "size-9",
        "icon-sm": "size-8",
        "icon-xs": "size-7 rounded-[5px] [&_svg:not([class*='size-']):not([class*=' h-']):not([class^='h-'])]:size-3.5",
      },
    },
    compoundVariants: [{ variant: "link", className: "h-auto px-0" }],
    defaultVariants: { variant: "default", size: "default" },
  },
);

export interface ButtonProps
  extends React.ButtonHTMLAttributes<HTMLButtonElement>,
    VariantProps<typeof buttonVariants> {
  /** Shows a spinner, sets aria-busy and disables the button. */
  loading?: boolean;
  /** Render the child element (e.g. a router <Link>) with button styling. */
  asChild?: boolean;
}

const Button = React.forwardRef<HTMLButtonElement, ButtonProps>(
  ({ className, variant, size, loading = false, asChild = false, disabled, children, ...props }, ref) => {
    const classes = cn(buttonVariants({ variant, size }), className);
    if (asChild) {
      return (
        <Slot ref={ref} className={classes} aria-busy={loading || undefined} {...props}>
          {children}
        </Slot>
      );
    }
    return (
      <button
        ref={ref}
        className={classes}
        disabled={disabled || loading}
        aria-busy={loading || undefined}
        {...props}
      >
        {loading && <Loader2 className="animate-spin" aria-hidden="true" />}
        {children}
      </button>
    );
  },
);
Button.displayName = "Button";

export { Button };
