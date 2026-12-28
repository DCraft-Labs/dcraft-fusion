import { NavLink } from "react-router-dom";
import { cn } from "@/lib/utils";

const LINKS = [
  { to: "/alerts", label: "Alerts", end: true },
  { to: "/alerts/rules", label: "Rules", end: false },
  { to: "/alerts/channels", label: "Channels", end: false },
  { to: "/alerts/escalation", label: "Escalation", end: false },
  { to: "/alerts/suppressions", label: "Suppressions", end: false },
];

/** Moves between the alerting areas; the sidebar only links to the alert list. */
export function AlertsSubnav({ className }: { className?: string }) {
  return (
    <nav aria-label="Alerting" className={cn("-mt-2 overflow-x-auto overflow-y-hidden border-b border-border", className)}>
      <ul className="flex min-w-max gap-1">
        {LINKS.map((l) => (
          <li key={l.to}>
            <NavLink
              to={l.to}
              end={l.end}
              className={({ isActive }) =>
                cn(
                  "relative inline-flex h-10 items-center px-3 text-ui font-medium outline-none transition-colors duration-150",
                  "focus-visible:rounded-md focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring",
                  "after:absolute after:inset-x-3 after:bottom-[-1px] after:h-0.5 after:rounded-full after:transition-colors",
                  isActive
                    ? "text-foreground after:bg-primary"
                    : "text-muted-foreground after:bg-transparent hover:text-foreground",
                )
              }
            >
              {l.label}
            </NavLink>
          </li>
        ))}
      </ul>
    </nav>
  );
}
