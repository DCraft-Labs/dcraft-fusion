import { Check, Loader2, Minus, X } from "lucide-react";

export type TestCheck = { label: string; status: "pending" | "running" | "success" | "error"; message?: string };

const checkIcon = (status: TestCheck["status"]) => {
  switch (status) {
    case "success":
      return <Check className="size-4 shrink-0 text-success" aria-hidden="true" />;
    case "error":
      return <X className="size-4 shrink-0 text-destructive" aria-hidden="true" />;
    case "running":
      return <Loader2 className="size-4 shrink-0 animate-spin text-primary" aria-hidden="true" />;
    default:
      return <Minus className="size-4 shrink-0 text-faint" aria-hidden="true" />;
  }
};

export function TestChecks({ checks }: { checks: TestCheck[] }) {
  return (
    <ul className="divide-y divide-border-subtle rounded-lg border border-border">
      {checks.map((check) => (
        <li key={check.label} className="flex items-start gap-3 px-3.5 py-2.5 text-ui">
          <span className="mt-0.5">{checkIcon(check.status)}</span>
          <div className="min-w-0 flex-1">
            <p className="font-medium text-foreground">{check.label}</p>
            {check.message && <p className="mt-0.5 break-words text-xs text-muted-foreground">{check.message}</p>}
          </div>
        </li>
      ))}
    </ul>
  );
}
