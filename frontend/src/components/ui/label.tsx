import * as React from "react";
import * as LabelPrimitive from "@radix-ui/react-label";
import { cva, type VariantProps } from "class-variance-authority";
import { cn } from "@/lib/utils";

const labelVariants = cva(
  "inline-flex items-center gap-1.5 text-ui font-medium leading-5 text-foreground peer-disabled:cursor-not-allowed peer-disabled:opacity-60",
);

const Label = React.forwardRef<
  React.ElementRef<typeof LabelPrimitive.Root>,
  React.ComponentPropsWithoutRef<typeof LabelPrimitive.Root> &
    VariantProps<typeof labelVariants> & {
      /** Appends a quiet "Optional" marker. */
      optional?: boolean;
      /** Appends a required marker (visual only; still set `required` on the input). */
      required?: boolean;
    }
>(({ className, optional, required, children, ...props }, ref) => (
  <LabelPrimitive.Root ref={ref} className={cn(labelVariants(), className)} {...props}>
    {children}
    {required && (
      <span className="text-destructive" aria-hidden="true">
        *
      </span>
    )}
    {optional && <span className="font-normal text-muted-foreground">Optional</span>}
  </LabelPrimitive.Root>
));
Label.displayName = LabelPrimitive.Root.displayName;

export { Label };
