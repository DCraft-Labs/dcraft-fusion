import { cn } from "@/lib/utils";
import { CopyButton } from "./copy-button";

interface CopyableIdProps {
  value: string;
  /**
   * `middle` (default): keep head and tail (740129ac…6a27) of opaque ids (UUIDs,
   * hashes); readable ids are shown whole, cut at the end if they don't fit.
   * `end`: CSS ellipsis to fit the container. `none`: show in full.
   */
  truncate?: "middle" | "end" | "none";
  /** Characters kept on each side for `middle` truncation (default 8 / 4). */
  head?: number;
  tail?: number;
  /** Name used for the copy button label and toast ("connection ID"). */
  label?: string;
  className?: string;
}

/** Monospace identifier with copy-to-clipboard. Full value is in the title tooltip. */
export function CopyableId({ value, truncate = "middle", head = 8, tail = 4, label = "ID", className }: CopyableIdProps) {
  const opaque = /^[0-9a-f-]+$/i.test(value);
  const mode = truncate === "middle" && !opaque ? "end" : truncate;
  const shown =
    mode === "middle" && value.length > head + tail + 1 ? `${value.slice(0, head)}…${value.slice(-tail)}` : value;
  return (
    <span className={cn("inline-flex min-w-0 max-w-full items-center gap-0.5 align-middle", className)}>
      <code
        title={value}
        className={cn(
          "min-w-0 rounded-[4px] font-mono text-xs text-muted-foreground",
          mode === "end" ? "truncate" : "whitespace-nowrap",
          mode === "none" && "whitespace-normal break-all",
        )}
      >
        {shown}
      </code>
      <CopyButton value={value} label={label} className="-my-1 shrink-0" />
    </span>
  );
}
