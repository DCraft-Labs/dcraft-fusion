import { loadFailed } from "@/lib/query-client";
import { formatApiDetail } from "@/lib/api-errors";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { CodeBlock } from "@/components/ui/code-block";
import { InlineAlert } from "@/components/ui/inline-alert";
import { useControls, useOwnLimits, type Stages } from "./watch";

const STAGES: [keyof Stages, string, string][] = [
  ["before", "Stopped before it runs", "Nothing. This warehouse has no limit that refuses a query before it starts."],
  ["during", "Stopped while it runs", "Nothing."],
  ["after", "Only reported", "Nothing."],
];

/** What can be stopped for queries that go to the warehouse directly, and what its administrator can set there. */
export function WarehouseLimits({ id }: { id: string }) {
  const query = useControls(id);
  if (loadFailed(query)) return <InlineAlert tone="error" title="Couldn't load the limits of the warehouse" action={<Button type="button" size="sm" variant="outline" onClick={() => query.refetch()}>Retry</Button>} />;
  if (!query.data) return null;
  const { stages, gateway, documentation, controls } = query.data;
  return (
    <>
      <section className="space-y-3 border-t border-border pt-4">
        <h3 className="text-ui font-medium">What is stopped, and when</h3>
        {STAGES.map(([stage, title, none]) => (
          <div key={stage}>
            <h4 className="text-xs font-medium">{title}</h4>
            {stages[stage].length === 0 ? <p className="text-xs text-muted-foreground">{none}</p> : (
              <ul className="list-disc space-y-1 pl-5 text-xs text-muted-foreground">
                {stages[stage].map((s) => <li key={s.what}>{s.what}{s.by === "warehouse" && stage !== "after" && " Your administrator sets this in the warehouse."}</li>)}
              </ul>
            )}
          </div>
        ))}
        <p className="text-xs text-muted-foreground">{gateway}</p>
      </section>
      <section className="space-y-3 border-t border-border pt-4">
        <div>
          <h3 className="text-ui font-medium">Limits of the warehouse itself</h3>
          <p className="text-xs text-muted-foreground">
            For your administrator. We never run these. They use the limits that were saved last.{" "}
            <a href={documentation} target="_blank" rel="noreferrer" className="text-accent-text hover:underline">Documentation</a>
          </p>
        </div>
        <InForce id={id} />
        {controls.map((c) => (
          <div key={c.title} className="space-y-1.5">
            <CodeBlock title={c.title} code={c.command} language="text" defaultWrap />
            <p className="text-xs text-muted-foreground">{c.effect} Needs: {c.who}.</p>
          </div>
        ))}
      </section>
    </>
  );
}

/** Asked only on a click, because it signs in to the warehouse. */
function InForce({ id }: { id: string }) {
  const ask = useOwnLimits(id);
  return (
    <div className="space-y-2">
      <Button type="button" size="sm" variant="outline" loading={ask.isFetching} onClick={() => ask.refetch()}>See which are set now</Button>
      {ask.isError && <InlineAlert tone="error" title="The warehouse could not be asked">{formatApiDetail(ask.error)}</InlineAlert>}
      {!ask.isError && ask.data && (
        <ul className="space-y-1 text-xs">
          {ask.data.map((l) => (
            <li key={l.title} className="flex flex-wrap items-center gap-2">
              <Badge variant={l.on ? "success" : l.on === null ? "outline" : "warning"}>{l.on ? "Set" : l.on === null ? "Not known" : "Not set"}</Badge>
              <span className="font-medium">{l.title}</span><span className="text-muted-foreground">{l.detail}</span>
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}
