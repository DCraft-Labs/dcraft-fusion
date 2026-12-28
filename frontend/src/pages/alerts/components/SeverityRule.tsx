import { QueryError } from "./QueryError";
import { SeverityBadge } from "./SeverityBadge";
import { useSeverityRule } from "./api";

/** Why an alert has the severity it has. */
export function SeverityWhy({ type, byRule }: { type: string; byRule: boolean }) {
  const { data } = useSeverityRule();
  if (byRule) return <>Chosen in the alert rule</>;
  const kind = data?.kinds.find((k) => k.alert_type === type);
  if (!kind) return <>Set by the part that raised it</>;
  return <>{kind.level ? data!.levels.find((l) => l.level === kind.level)?.meaning : kind.why}</>;
}

/** The whole rule: what each level means, and which level each alert gets. */
export function SeverityRuleList() {
  const { data, isError, error, refetch } = useSeverityRule();
  if (!data) return isError ? <QueryError what="the severity rule" error={error} onRetry={() => refetch()} /> : null;
  const depends = data.kinds.filter((k) => !k.level);
  return (
    <div className="space-y-5">
      <dl className="divide-y divide-border-subtle rounded-lg border border-border">
        {data.levels.map((l) => (
          <div key={l.level} className="grid grid-cols-1 gap-2 px-4 py-3 text-ui sm:grid-cols-[7rem_minmax(0,1fr)]">
            <dt>
              <SeverityBadge severity={l.level} />
            </dt>
            <dd className="space-y-1">
              <p>{l.meaning}</p>
              <p className="text-xs text-muted-foreground">
                {data.kinds
                  .filter((k) => k.level === l.level)
                  .map((k) => k.label)
                  .filter((label, i, all) => all.indexOf(label) === i)
                  .join(", ")}
              </p>
            </dd>
          </div>
        ))}
      </dl>
      <div className="space-y-1 text-ui">
        <p className="font-medium">Depends on the case</p>
        <ul className="space-y-1 text-xs text-muted-foreground">
          {depends.map((k) => (
            <li key={k.alert_type}>
              <span className="text-foreground">{k.label}:</span> {k.why}
            </li>
          ))}
        </ul>
      </div>
    </div>
  );
}
