import * as React from "react";
import { cn } from "@/lib/utils";
import { fieldClasses } from "./field-styles";

const Input = React.forwardRef<HTMLInputElement, React.InputHTMLAttributes<HTMLInputElement>>(
  ({ className, type, ...props }, ref) => (
    <input
      type={type}
      className={cn(
        fieldClasses,
        "flex h-9 py-1 pointer-coarse:h-11 read-only:bg-surface-1",
        "file:mr-3 file:h-full file:border-0 file:bg-transparent file:text-ui file:font-medium file:text-foreground",
        type === "number" && "num",
        className,
      )}
      ref={ref}
      {...props}
    />
  ),
);
Input.displayName = "Input";

export { Input };
