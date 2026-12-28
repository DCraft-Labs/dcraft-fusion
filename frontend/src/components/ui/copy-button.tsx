import { useEffect, useRef, useState } from "react";
import { Check, Copy } from "lucide-react";
import { cn, copyToClipboard } from "@/lib/utils";
import { toast } from "@/hooks/use-toast";
import { Button, type ButtonProps } from "./button";

interface CopyButtonProps extends Omit<ButtonProps, "value" | "onClick" | "children"> {
  value: string;
  /** What is being copied, for the accessible name and toast ("Copy connection ID"). */
  label?: string;
  /** Show a toast on success (default true). */
  notify?: boolean;
  /** Visible text next to the icon. */
  children?: React.ReactNode;
}

/** Icon button that copies `value`, swaps to a check for 1.5s and confirms with a toast. */
export function CopyButton({
  value,
  label = "value",
  notify = true,
  size = "icon-xs",
  variant = "ghost",
  className,
  children,
  ...props
}: CopyButtonProps) {
  const [copied, setCopied] = useState(false);
  const timer = useRef<number | undefined>(undefined);
  useEffect(() => () => window.clearTimeout(timer.current), []);

  const onClick = async (e: React.MouseEvent) => {
    e.stopPropagation();
    e.preventDefault();
    const ok = await copyToClipboard(value);
    if (ok) {
      setCopied(true);
      window.clearTimeout(timer.current);
      timer.current = window.setTimeout(() => setCopied(false), 1500);
      if (notify) toast({ title: "Copied to clipboard" });
    } else {
      toast({ title: "Couldn't copy", description: "Your browser blocked clipboard access. Select the text and copy it manually.", variant: "destructive" });
    }
  };

  return (
    <Button
      type="button"
      variant={variant}
      size={size}
      onClick={onClick}
      aria-label={children ? undefined : `Copy ${label}`}
      title={`Copy ${label}`}
      data-no-row-click=""
      className={cn(copied && "text-[var(--status-healthy)] hover:text-[var(--status-healthy)]", className)}
      {...props}
    >
      {copied ? <Check aria-hidden="true" /> : <Copy aria-hidden="true" />}
      {children}
      <span className="sr-only" aria-live="polite">
        {copied ? "Copied" : ""}
      </span>
    </Button>
  );
}
