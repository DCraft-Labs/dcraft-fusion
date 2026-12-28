import * as React from "react";
import * as SwitchPrimitives from "@radix-ui/react-switch";
import { cn } from "@/lib/utils";

const Switch = React.forwardRef<
  React.ElementRef<typeof SwitchPrimitives.Root>,
  React.ComponentPropsWithoutRef<typeof SwitchPrimitives.Root>
>(({ className, ...props }, ref) => (
  <SwitchPrimitives.Root
    className={cn(
      "peer relative hit-area inline-flex h-5 w-9 shrink-0 cursor-pointer items-center rounded-full border border-transparent p-px",
      "transition-colors duration-150 ease-out",
      "data-[state=checked]:bg-accent-solid data-[state=unchecked]:bg-surface-4 data-[state=unchecked]:border-border-strong",
      "disabled:cursor-not-allowed disabled:opacity-45",
      className,
    )}
    {...props}
    ref={ref}
  >
    <SwitchPrimitives.Thumb
      className={cn(
        "pointer-events-none block size-4 rounded-full bg-white shadow-[0_1px_2px_oklch(0_0_0/0.3)] ring-0",
        "transition-transform duration-150 ease-out data-[state=checked]:translate-x-4 data-[state=unchecked]:translate-x-0",
      )}
    />
  </SwitchPrimitives.Root>
));
Switch.displayName = SwitchPrimitives.Root.displayName;

export { Switch };
