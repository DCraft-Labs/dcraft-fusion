import * as React from "react";
import { cn } from "@/lib/utils";
import { fieldClasses } from "./field-styles";

const Textarea = React.forwardRef<HTMLTextAreaElement, React.TextareaHTMLAttributes<HTMLTextAreaElement>>(
  ({ className, ...props }, ref) => (
    <textarea
      className={cn(fieldClasses, "flex min-h-20 resize-y py-2 leading-relaxed", className)}
      ref={ref}
      {...props}
    />
  ),
);
Textarea.displayName = "Textarea";

export { Textarea };
