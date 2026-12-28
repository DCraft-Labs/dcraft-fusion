import { Link } from "react-router-dom";
import {
  ChevronRight,
  Cpu,
  Gauge,
  KeyRound,
  User,
  Users,
  type LucideIcon,
} from "lucide-react";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Section } from "@/components/ui/section";


interface SettingsItem {
  title: string;
  description: string;
  icon: LucideIcon;
  to: string;
}

const ACCOUNT_ITEMS: SettingsItem[] = [
  {
    title: "Profile",
    description: "Name, email address, and display theme.",
    icon: User,
    to: "/settings/profile",
  },
  {
    title: "Password",
    description: "Change the password you use to sign in.",
    icon: KeyRound,
    to: "/settings/password",
  },
];

const WORKSPACE_ITEMS: SettingsItem[] = [
  {
    title: "People",
    description: "Who may sign in, their roles, and the customers they belong to.",
    icon: Users,
    to: "/settings/people",
  },
  {
    title: "Usage of this product",
    description: "Rows, tables, seats and modules per customer, with a signed report each month.",
    icon: Gauge,
    to: "/settings/usage",
  },
  {
    title: "Resource config",
    description: "Cluster CPU, memory, and compute pool sizing for admission control.",
    icon: Cpu,
    to: "/resource-config",
  },
];

function SettingsList({ items }: { items: SettingsItem[] }) {
  return (
    <ul role="list" className="divide-y divide-border-subtle">
      {items.map((item) => {
        const Icon = item.icon;
        return (
          <li key={item.to}>
            <Link
              to={item.to}
              className="group flex min-h-14 items-center gap-3.5 px-4 py-3 outline-none transition-colors duration-150 hover:bg-surface-1 focus-visible:bg-surface-1 focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring"
            >
              <span
                className="flex size-8 shrink-0 items-center justify-center rounded-md border border-border bg-surface-1 text-muted-foreground transition-colors group-hover:text-foreground"
                aria-hidden="true"
              >
                <Icon className="size-4" />
              </span>
              <span className="min-w-0 flex-1">
                <span className="block text-sm font-medium text-foreground">{item.title}</span>
                <span className="block text-ui text-muted-foreground">{item.description}</span>
              </span>
              <ChevronRight
                className="size-4 shrink-0 text-faint transition-transform duration-150 group-hover:translate-x-0.5 group-hover:text-muted-foreground"
                aria-hidden="true"
              />
            </Link>
          </li>
        );
      })}
    </ul>
  );
}

export function SettingsPage() {
  return (
    <Page width="narrow">
      <PageHeader title="Settings" />

      <Section title="Account" variant="panel" flush>
        <SettingsList items={ACCOUNT_ITEMS} />
      </Section>

      <Section title="Workspace" variant="panel" flush>
        <SettingsList items={WORKSPACE_ITEMS} />
      </Section>
    </Page>
  );
}
