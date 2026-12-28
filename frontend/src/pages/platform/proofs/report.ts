import { formatNumber } from "@/lib/utils";
import { VERDICT, type Beside, type BesideColumn, type Result, type RunDetail, type VerdictName } from "./api";
import { differences, kindName, rows, what } from "./words";

const RIGHT: VerdictName[] = ["same", "repaired"];

/** What the numbers allow to say, and no more. Whether to switch is for the reader to decide. */
export function conclusion(run: RunDetail, b: Beside): { tone: "success" | "warning" | "error"; title: string; body: string } {
  const theirs = b.name || "the other tool";
  if (!b.other || !b.verdict || !run.verdict) return { tone: "error", title: `${b.name || "The other tool"} could not be compared`, body: b.reason };
  const ours = differences(run.counts), other = differences(b.other);
  const shared = `${rows(b.both_right)} are right in both copies.`;
  const limits = [run.verdict === "partly" || run.verdict === "uncertain" ? `This copy: ${run.reason}.` : "",
    b.verdict.verdict === "partly" || b.verdict.verdict === "uncertain" ? `${b.name || "The other tool"}: ${b.verdict.reason}.` : ""].filter(Boolean).join(" ");
  const body = [shared, limits].filter(Boolean).join(" ");
  if (ours && other) return { tone: "error", title: `Both copies differ from the source. This copy: ${ours}. ${b.name || "The other tool"}: ${other}`, body };
  if (ours) return { tone: "error", title: `This copy differs from the source (${ours}), and no difference was found in the one of ${theirs}`, body };
  const sure = RIGHT.includes(run.verdict);
  if (other) return { tone: sure ? "success" : "warning", title: `No difference was found in this copy. The one of ${theirs} differs from the source: ${other}`, body };
  return { tone: sure && b.verdict.verdict === "same" ? "success" : "warning", title: "No difference was found in either copy", body };
}

export function factsOf(run: RunDetail, b: Beside): { label: string; ours: string; theirs: string }[] {
  const mine = run.result, theirs = b.other;
  if (!mine || !theirs) return [];
  const row = (label: string, of: (r: Result) => number) => ({ label, ours: formatNumber(of(mine)), theirs: formatNumber(of(theirs)) });
  return [
    { label: "Result", ours: run.verdict ? VERDICT[run.verdict].label : "", theirs: b.verdict ? VERDICT[b.verdict.verdict].label : "" },
    row("Rows in the source", (r) => r.source_rows),
    row("Rows in the copy", (r) => r.lake_rows),
    row("Missing", (r) => r.missing),
    row("Too many", (r) => r.extra),
    row("With a different value", (r) => r.different),
    row("There more than once", (r) => r.duplicates),
    row("Could not be confirmed", (r) => r.unconfirmed),
    { label: "Wrong only here", ours: formatNumber(b.only_ours_wrong), theirs: formatNumber(b.only_theirs_wrong) },
    { label: "Wrong in both", ours: formatNumber(b.both_wrong), theirs: formatNumber(b.both_wrong) },
  ];
}

export const sideColumn = (c: BesideColumn, side: "ours" | "theirs") =>
  side === "ours" ? { type: c.ours, wrong: c.ours_different, note: c.ours_note } : { type: c.theirs, wrong: c.theirs_different, note: c.theirs_note };

const escape = (text: unknown) => String(text ?? "").replace(/[&<>"']/g, (c) => `&#${c.charCodeAt(0)};`);
const table = (head: string[], body: string[][]) =>
  `<table><thead><tr>${head.map((h) => `<th>${escape(h)}</th>`).join("")}</tr></thead><tbody>${body.map((r) => `<tr>${r.map((c) => `<td>${escape(c)}</td>`).join("")}</tr>`).join("")}</tbody></table>`;

/** One page to print or to pass on. It holds names of tables and columns and counts, no rows. */
export function reportOf(run: RunDetail, b: Beside): string {
  const theirs = b.name || "Other tool", end = conclusion(run, b);
  const cell = (c: BesideColumn, side: "ours" | "theirs") => {
    const s = sideColumn(c, side);
    return [s.type || "none", s.wrong > 0 ? `${formatNumber(s.wrong)} different` : "", s.note].filter(Boolean).join("; ");
  };
  return `<!doctype html><html lang="en"><head><meta charset="utf-8"><title>${escape(`Comparison of ${run.table_ref}`)}</title><style>
body{font:14px/1.5 system-ui,sans-serif;max-width:60rem;margin:2rem auto;padding:0 1rem;color:#1b1f24}table{border-collapse:collapse;width:100%;margin:1rem 0}
th,td{border:1px solid #ccd1d8;padding:.35rem .6rem;text-align:left;vertical-align:top;overflow-wrap:anywhere}th{background:#f3f5f7}</style></head><body>
<h1>${escape(run.table_ref)}: two copies compared with their source</h1>
<p>${escape(`Finished ${run.finished_at ? new Date(run.finished_at).toISOString() : ""}. ${what({ ...run.options, other: undefined })}.`)}</p>
<h2>Result</h2><p><strong>${escape(end.title)}.</strong> ${escape(end.body)}</p>
<h2>Rows</h2>${table(["Compared with the source", `This copy (${kindName(run.copy_kind)}, ${run.copy_name ?? ""})`, `${theirs} (${kindName(b.kind)}, ${run.options.other?.schema}.${run.options.other?.table})`],
    factsOf(run, b).map((f) => [f.label, f.ours, f.theirs]))}
<h2>Columns</h2>${table(["Column", "Type in the source", "This copy", theirs], b.columns.map((c) => [c.column, c.source, cell(c, "ours"), cell(c, "theirs")]))}
<h2>How it was compared</h2><ul><li>Each copy was compared with the source by key, not with the other copy.</li>
<li>A row counts as wrong when it differed twice while the row of the source did not change in between.</li>
${run.options.recent ? "<li>Only rows with a new time were compared. Changes and deletes of older rows are not part of this.</li>" : ""}
${[...(run.result?.notes ?? []).map((n) => `This copy: ${n}`), ...(b.other?.notes ?? []).map((n) => `${theirs}: ${n}`)].map((n) => `<li>${escape(n)}</li>`).join("")}</ul></body></html>`;
}

export function saveReport(run: RunDetail): void {
  if (!run.result?.beside) return;
  const link = document.createElement("a");
  link.href = URL.createObjectURL(new Blob([reportOf(run, run.result.beside)], { type: "text/html" }));
  link.download = `comparison-${run.table_ref}-${(run.finished_at ?? "").slice(0, 10)}.html`;
  link.click();
  setTimeout(() => URL.revokeObjectURL(link.href), 10_000);
}
