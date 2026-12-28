import { useEffect } from "react";
import { useNavigate } from "react-router-dom";
import * as Dialog from "@radix-ui/react-dialog";
import { Command } from "cmdk";
import { Check, CornerDownLeft, Moon, Plus, Search, Sun, Monitor, type LucideIcon } from "lucide-react";
import { useCommandPalette } from "./palette";
import { NAV_GROUPS, PALETTE_EXTRA, CREATE_ACTIONS } from "@/lib/nav";
import { useThemeStore, type ThemePreference } from "@/stores/theme-store";

const ITEM =
  "group flex cursor-pointer select-none items-center gap-3 rounded-md px-2.5 py-2 text-ui text-foreground outline-none pointer-coarse:py-3 data-[selected=true]:bg-surface-3 data-[disabled=true]:opacity-45";

function Row({ icon: Icon, label, hint, active }: { icon: LucideIcon; label: string; hint?: string; active?: boolean }) {
  return (
    <>
      <Icon className="size-4 shrink-0 text-muted-foreground group-data-[selected=true]:text-foreground" aria-hidden="true" />
      <span className="min-w-0 flex-1 truncate">{label}</span>
      {active && <Check className="size-4 shrink-0 text-accent-text" aria-hidden="true" />}
      {hint && <span className="shrink-0 text-xs text-faint">{hint}</span>}
      <CornerDownLeft
        className="hidden size-3.5 shrink-0 text-muted-foreground group-data-[selected=true]:block max-sm:!hidden"
        aria-hidden="true"
      />
    </>
  );
}

const THEMES: Array<{ value: ThemePreference; label: string; icon: LucideIcon }> = [
  { value: "dark", label: "Dark theme", icon: Moon },
  { value: "light", label: "Light theme", icon: Sun },
  { value: "system", label: "System theme", icon: Monitor },
];

/**
 * Command palette (Cmd/Ctrl+K): jump to any page, start a create flow, switch
 * theme. Full-screen on <640px. cmdk + Radix Dialog provide focus trap, arrow
 * navigation and Esc to close.
 */
export function CommandPalette() {
  const open = useCommandPalette((s) => s.open);
  const setOpen = useCommandPalette((s) => s.setOpen);
  const navigate = useNavigate();
  const preference = useThemeStore((s) => s.preference);
  const setPreference = useThemeStore((s) => s.setPreference);

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if ((e.key === "k" || e.key === "K") && (e.metaKey || e.ctrlKey)) {
        e.preventDefault();
        useCommandPalette.getState().toggle();
      }
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  }, []);

  const go = (to: string) => {
    setOpen(false);
    navigate(to);
  };

  return (
    <Command.Dialog
      open={open}
      onOpenChange={setOpen}
      label="Search and commands"
      shouldFilter
      loop
      overlayClassName="fx-overlay fixed inset-0 z-[var(--z-overlay)] bg-[var(--overlay)]"
      contentClassName="fx-pop fixed inset-0 z-[var(--z-modal)] outline-none sm:inset-auto sm:left-1/2 sm:top-[12vh] sm:w-[min(640px,calc(100vw-2rem))] sm:-translate-x-1/2"
      className="flex h-dvh flex-col overflow-hidden bg-surface-2 text-foreground sm:h-auto sm:rounded-xl sm:border sm:border-border sm:shadow-[var(--shadow-pop)]"
    >
      <Dialog.Title className="sr-only">Search and commands</Dialog.Title>
      <div className="flex shrink-0 items-center gap-2 border-b border-border px-3 sm:px-4">
        <Search className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
        <Command.Input
          placeholder="Search pages and actions"
          className="h-14 min-w-0 flex-1 bg-transparent text-base text-foreground outline-none placeholder:text-muted-foreground sm:h-13 sm:text-sm"
        />
        <button
          type="button"
          onClick={() => setOpen(false)}
          className="shrink-0 rounded-md px-2 py-1.5 text-ui font-medium text-accent-text sm:hidden"
        >
          Cancel
        </button>
        <kbd className="hidden h-5 shrink-0 items-center rounded-[4px] border border-border bg-surface-1 px-1.5 font-sans text-[11px] font-medium text-muted-foreground sm:inline-flex">
          Esc
        </kbd>
      </div>

      <Command.List className="min-h-0 flex-1 overflow-y-auto overscroll-contain p-2 sm:max-h-[min(60vh,440px)] [&_[cmdk-group-heading]]:px-2.5 [&_[cmdk-group-heading]]:pb-1.5 [&_[cmdk-group-heading]]:pt-3 [&_[cmdk-group-heading]]:text-xs [&_[cmdk-group-heading]]:font-medium [&_[cmdk-group-heading]]:text-faint [&_[cmdk-group]:first-child_[cmdk-group-heading]]:pt-1.5">
        <Command.Empty className="px-4 py-10 text-center text-ui text-muted-foreground">
          No pages or actions match that search.
        </Command.Empty>

        <Command.Group heading="Create">
          {CREATE_ACTIONS.map((a) => (
            <Command.Item key={a.to} value={`create new ${a.label} ${a.to}`} onSelect={() => go(a.to)} className={ITEM}>
              <Row icon={Plus} label={a.label} />
            </Command.Item>
          ))}
        </Command.Group>

        {NAV_GROUPS.map((group) => (
          <Command.Group key={group.title} heading={group.title}>
            {group.items.map((item) => (
              <Command.Item
                key={item.to}
                value={`${item.label} ${item.to} ${item.keywords ?? ""}`}
                onSelect={() => go(item.to)}
                className={ITEM}
              >
                <Row icon={item.icon} label={item.label} />
              </Command.Item>
            ))}
          </Command.Group>
        ))}

        <Command.Group heading="More">
          {PALETTE_EXTRA.map((item) => (
            <Command.Item
              key={item.to}
              value={`${item.label} ${item.to} ${item.keywords ?? ""}`}
              onSelect={() => go(item.to)}
              className={ITEM}
            >
              <Row icon={item.icon} label={item.label} />
            </Command.Item>
          ))}
        </Command.Group>

        <Command.Group heading="Appearance">
          {THEMES.map((t) => (
            <Command.Item
              key={t.value}
              value={`theme appearance ${t.label} ${t.value}`}
              onSelect={() => setPreference(t.value)}
              className={ITEM}
            >
              <Row icon={t.icon} label={t.label} active={preference === t.value} />
            </Command.Item>
          ))}
        </Command.Group>
      </Command.List>

      <div className="hidden shrink-0 items-center gap-4 border-t border-border-subtle px-4 py-2 text-xs text-muted-foreground sm:flex">
        <span className="inline-flex items-center gap-1.5">
          <kbd className="rounded-[4px] border border-border bg-surface-1 px-1 font-sans">↑</kbd>
          <kbd className="rounded-[4px] border border-border bg-surface-1 px-1 font-sans">↓</kbd>
          to navigate
        </span>
        <span className="inline-flex items-center gap-1.5">
          <kbd className="rounded-[4px] border border-border bg-surface-1 px-1 font-sans">↵</kbd>
          to open
        </span>
      </div>
    </Command.Dialog>
  );
}
