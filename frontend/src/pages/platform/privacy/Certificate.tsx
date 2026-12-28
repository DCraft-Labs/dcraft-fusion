import { useQuery } from "@tanstack/react-query";
import { Download } from "lucide-react";
import { loadFailed } from "@/lib/query-client";
import { Button } from "@/components/ui/button";
import { ErrorState } from "@/components/ui/error-state";
import { Section } from "@/components/ui/section";
import { Skeleton } from "@/components/ui/skeleton";
import { get } from "../api";
import { count } from "../labels";

interface CertificateBody {
  erasure_request_id: string;
  statement: string;
  how_it_was_checked: string[];
  time_travel: string;
  not_checked: string[];
  said_to_be_gone?: { statement: string; copies: { table_ref: string; destination: string | null; said_at: string; note: string | null }[] };
  places?: { statement: string; places: { place: string; kind: string; state: string; how_we_know: string | null; gone_by: string | null; problem: string | null; notes?: string[] }[] };
  ledger: { seq: number }[];
  signature: { algorithm: string; key_id: string; value: string };
}

function download(body: CertificateBody) {
  const url = URL.createObjectURL(new Blob([JSON.stringify(body, null, 2)], { type: "application/json" }));
  const link = document.createElement("a");
  link.href = url;
  link.download = `erasure-${body.erasure_request_id}.json`;
  link.click();
  URL.revokeObjectURL(url);
}

function Points({ title, items }: { title: string; items: string[] }) {
  return (
    <div className="space-y-1.5">
      <h3 className="text-ui font-medium">{title}</h3>
      <ul className="list-disc space-y-1 pl-5 text-ui text-muted-foreground">{items.map((text) => <li key={text}>{text}</li>)}</ul>
    </div>
  );
}

export function Certificate({ requestId }: { requestId: string }) {
  const query = useQuery({
    queryKey: ["platform", "privacy", "certificate", requestId],
    queryFn: () => get<CertificateBody>(`/privacy/erasures/${requestId}/certificate`),
  });
  const c = query.data;
  return (
    <Section
      variant="panel"
      title="Certificate"
      description={c?.statement}
      actions={c && <Button size="sm" variant="outline" onClick={() => download(c)}><Download />Download</Button>}
    >
      {loadFailed(query) ? (
        <ErrorState variant="plain" size="sm" error={query.error} title="Couldn't load the certificate" onRetry={() => query.refetch()} />
      ) : !c ? (
        <Skeleton className="h-40 w-full" />
      ) : (
        <div className="space-y-5">
          <Points title="How it was checked" items={c.how_it_was_checked} />
          <Points title="What was not checked" items={c.not_checked} />
          {!!c.places?.places.length && (
            <Points
              title="Places outside this product"
              items={c.places.places.map((p) => `${p.place} (${p.kind}): ${p.state}${p.gone_by ? `, gone by ${p.gone_by.slice(0, 10)}` : ""}.${p.how_we_know ? ` ${p.how_we_know}.` : ""}${p.problem ? ` ${p.problem}.` : ""}${p.notes?.length ? ` ${p.notes.join(" ")}` : ""}`)}
            />
          )}
          {!!c.said_to_be_gone?.copies.length && (
            <Points
              title="Copies that someone said are gone"
              items={c.said_to_be_gone.copies.map((g) => `${g.table_ref} in ${g.destination ?? "a deleted destination"}, said on ${g.said_at.slice(0, 10)}: ${g.note}`)}
            />
          )}
          <p className="text-ui text-muted-foreground">
            Signed with key {c.signature.key_id} ({c.signature.algorithm}). Anybody can check the file: send it to {window.location.origin}/api/v1/public/certificates/check, or
            use the program and the public keys at {window.location.origin}/api/v1/public/ledger-check.py and /signing-keys.
          </p>
          <p className="text-ui text-muted-foreground">{c.time_travel} The certificate lists {count(c.ledger.length, "entry", "entries")} of the evidence ledger.</p>
        </div>
      )}
    </Section>
  );
}
