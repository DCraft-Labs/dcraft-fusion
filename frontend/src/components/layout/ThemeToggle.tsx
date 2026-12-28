import { Moon, Sun, Monitor } from "lucide-react";
import { useThemeStore } from "@/stores/theme-store";
import { Tooltip } from "@/components/ui/tooltip";

/**
 * ThemeToggle: cycles dark -> light -> system. The icon reflects the current
 * preference; the label announces the next state.
 */
export function ThemeToggle() {
  const preference = useThemeStore((s) => s.preference);
  const cycle = useThemeStore((s) => s.cycle);

  const Icon = preference === "dark" ? Moon : preference === "light" ? Sun : Monitor;
  const next = preference === "dark" ? "light" : preference === "light" ? "system" : "dark";
  const label = `Theme: ${preference}. Switch to ${next}.`;

  return (
    <Tooltip content={`Switch to ${next} theme`} side="bottom">
      <button
        type="button"
        onClick={cycle}
        aria-label={label}
        className="relative hit-area flex size-9 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-surface-3 hover:text-foreground"
      >
        <Icon className="size-[18px]" />
      </button>
    </Tooltip>
  );
}
