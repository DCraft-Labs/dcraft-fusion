export type RowAction = "warn" | "aside" | "hold";

export interface Column {
  name: string;
  type: string | null;
  required: boolean;
  allowed: string[] | null;
  forbidden: string[] | null;
  action: RowAction | null;
  description: string;
}
export interface Body {
  description: string;
  columns: Column[];
  keys: string[];
  on_rows: RowAction;
  on_schema: "warn" | "hold";
  links_hold: boolean;
  fresh_minutes: number | null;
}
export interface Draft {
  stream_id: string;
  connection_id: string;
  connection_name: string;
  table_ref: string;
  number: number;
  enabled: boolean;
  body: Body | null;
}
export interface Rule {
  rule_id: string;
  text: string;
  rows: number;
}
export interface Contract extends Omit<Draft, "body"> {
  contract_id: string;
  body: Body;
  updated_at: string;
  owner: { name: string; active: boolean } | null;
  checked_rows: number;
  broken_rows: (Rule & { last_at: string })[];
  columns_differ: string[];
  behind_minutes: number | null;
  writer: "not_yet" | "silent" | "current" | "older";
  writer_seen_at: string | null;
  waiting: (Rule & { since: string })[];
}
export interface ContractVersion {
  number: number;
  enabled: boolean;
  reason: string;
  created_at: string;
}

export const TYPES = ["boolean", "int", "long", "float", "double", "decimal", "date", "time", "timestamp", "timestamptz", "string", "binary", "struct", "list"];
export const ACTION: Record<RowAction, string> = {
  warn: "Write them and warn",
  aside: "Set them aside",
  hold: "Hold the table",
};
export const WRITER: Record<Contract["writer"], string> = {
  not_yet: "The writer has not asked for this contract yet",
  silent: "The writer has not been heard from for 5 minutes",
  older: "The writer still checks an older version",
  current: "The writer checks this version",
};

export const needsSomebody = (c: Contract) => c.waiting.length > 0 || c.columns_differ.length > 0 || c.broken_rows.length > 0;

/** An empty text can be a forbidden value, so it is written with words in the list. */
export const EMPTY_TEXT = "(empty text)";

/** For the form: a forbidden empty text shows as words, so that it is not mistaken for an empty line. */
export const written = (body: Body): Body => ({
  ...body,
  columns: body.columns.map((c) => ({ ...c, forbidden: c.forbidden?.map((v) => (v === "" ? EMPTY_TEXT : v)) ?? null })),
});

/** What is sent: lines left empty in a list of values are not values. */
export const cleaned = (columns: Column[]): Column[] =>
  columns.map((c) => {
    const allowed = c.allowed?.filter((v) => v !== "") ?? [];
    const forbidden = c.forbidden?.filter((v) => v !== "").map((v) => (v === EMPTY_TEXT ? "" : v)) ?? [];
    return { ...c, allowed: allowed.length ? allowed : null, forbidden: forbidden.length ? forbidden : null };
  });
