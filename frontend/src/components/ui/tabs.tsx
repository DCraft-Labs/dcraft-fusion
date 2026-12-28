import * as React from "react";
import * as TabsPrimitive from "@radix-ui/react-tabs";
import { cn } from "@/lib/utils";

type TabsVariant = "line" | "pill";
const TabsVariantContext = React.createContext<TabsVariant>("line");

const Tabs = TabsPrimitive.Root;

/**
 * `variant="line"` (default): page/section tabs with an underline indicator.
 * `variant="pill"`: segmented control for switching views of one dataset.
 * Both scroll horizontally (no wrapping) when they don't fit.
 */
const TabsList = React.forwardRef<
  React.ComponentRef<typeof TabsPrimitive.List>,
  React.ComponentPropsWithoutRef<typeof TabsPrimitive.List> & { variant?: TabsVariant }
>(({ className, variant = "line", ...props }, ref) => (
  <TabsVariantContext.Provider value={variant}>
    <TabsPrimitive.List
      ref={ref}
      className={cn(
        "scrollbar-none max-w-full overflow-x-auto overscroll-x-contain text-muted-foreground",
        variant === "line"
          ? "flex w-full items-stretch gap-1 border-b border-border"
          : "inline-flex h-9 items-center gap-0.5 rounded-lg bg-surface-3 p-0.5",
        className,
      )}
      {...props}
    />
  </TabsVariantContext.Provider>
));
TabsList.displayName = TabsPrimitive.List.displayName;

const TabsTrigger = React.forwardRef<
  React.ComponentRef<typeof TabsPrimitive.Trigger>,
  React.ComponentPropsWithoutRef<typeof TabsPrimitive.Trigger>
>(({ className, onFocus, ...props }, ref) => {
  const variant = React.useContext(TabsVariantContext);
  return (
    <TabsPrimitive.Trigger
      ref={ref}
      onFocus={(e) => {
        e.currentTarget.scrollIntoView({ block: "nearest", inline: "nearest" });
        onFocus?.(e);
      }}
      className={cn(
        "inline-flex shrink-0 items-center justify-center gap-1.5 whitespace-nowrap text-ui font-medium outline-none",
        "transition-[color,background-color,box-shadow] duration-150 ease-out",
        "focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring",
        "disabled:pointer-events-none disabled:opacity-45 [&_svg]:size-4 [&_svg]:shrink-0",
        variant === "line"
          ? [
              "relative h-10 rounded-t-md px-3 hover:text-foreground pointer-coarse:h-11",
              "after:absolute after:inset-x-2 after:-bottom-px after:h-0.5 after:rounded-full after:bg-transparent after:transition-colors",
              "data-[state=active]:text-foreground data-[state=active]:after:bg-primary",
            ]
          : [
              "h-8 rounded-md px-3 hover:text-foreground",
              "data-[state=active]:bg-surface-2 data-[state=active]:text-foreground data-[state=active]:shadow-[var(--shadow-1)]",
            ],
        className,
      )}
      {...props}
    />
  );
});
TabsTrigger.displayName = TabsPrimitive.Trigger.displayName;

const TabsContent = React.forwardRef<
  React.ComponentRef<typeof TabsPrimitive.Content>,
  React.ComponentPropsWithoutRef<typeof TabsPrimitive.Content>
>(({ className, ...props }, ref) => (
  <TabsPrimitive.Content
    ref={ref}
    className={cn("mt-5 min-w-0 outline-none focus-visible:ring-2 focus-visible:ring-ring/40 rounded-md", className)}
    {...props}
  />
));
TabsContent.displayName = TabsPrimitive.Content.displayName;

export { Tabs, TabsList, TabsTrigger, TabsContent };
