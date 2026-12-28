import { Link } from "react-router-dom";
import { Cable, Database, HardDrive, Plus } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Section } from "@/components/ui/section";

const STEPS = [
  { num: "01", title: "Connect a source", detail: "Point Fusion at PostgreSQL, MySQL, or MongoDB and discover its tables.", icon: Database, to: "/sources/new" },
  { num: "02", title: "Add a destination", detail: "Register the Iceberg catalog or database that will receive changes.", icon: HardDrive, to: "/destinations/new" },
  { num: "03", title: "Create a connection", detail: "Choose tables, add transforms if you need them, and start copying.", icon: Cable, to: "/connections/new" },
];

export function OnboardingEmpty() {
  return (
    <Page fit width="medium">
      {/* relative: keeps absolutely positioned children inside the scroller */}
      <div className="relative min-h-0 flex-1 space-y-5 overflow-auto">
        <PageHeader
          title="Dashboard"
          description="Live throughput, the state of each connection and platform health will appear here once your first connection is running."
          actions={
            <Button asChild>
              <Link to="/sources/new">
                <Plus />
                Add source
              </Link>
            </Button>
          }
        />
        <Section variant="panel" title="Start your first copy" description="Three steps from a database to a live copy.">
          <ol className="grid gap-4 md:grid-cols-3">
            {STEPS.map((s) => (
              <li key={s.num}>
                <Link
                  to={s.to}
                  className="group flex h-full flex-col gap-3 rounded-lg border border-border bg-surface-1 p-4 transition-colors duration-150 hover:border-border-strong hover:bg-surface-3"
                >
                  <div className="flex items-center justify-between">
                    <span className="font-mono text-xs font-medium text-accent-text">{s.num}</span>
                    <s.icon className="size-4 text-muted-foreground transition-colors group-hover:text-foreground" aria-hidden="true" />
                  </div>
                  <div className="space-y-1">
                    <p className="text-sm font-semibold text-foreground">{s.title}</p>
                    <p className="text-ui text-muted-foreground">{s.detail}</p>
                  </div>
                </Link>
              </li>
            ))}
          </ol>
        </Section>
      </div>
    </Page>
  );
}
