export type TransformType =
  | "cast"
  | "string_op"
  | "math_op"
  | "mask"
  | "json_extract"
  | "json_flatten_inline"
  | "json_flatten_child"
  | "expression";

export interface JsonField {
  name: string;
  type: string;
}

/** A step as the server stores it. Other keys are kept, whatever they are. */
export interface SavedStep {
  id?: string;
  type: string;
  column?: string;
  output_column?: string;
  to_type?: string;
  op?: string;
  params?: Record<string, unknown>;
  strategy?: string;
  expression?: string;
  function?: string;
  json_path?: string;
  json_schema?: Record<string, unknown>;
  child_table?: string;
  parent_pk?: string;
  [key: string]: unknown;
}

export interface TransformStep {
  id: string;
  type: TransformType;
  output_column: string;
  to_type?: string;
  op?: string;
  params?: Record<string, unknown>;
  strategy?: string;
  expression?: string;
  /** json_flatten_inline: the fields to turn into columns, in order. */
  fields?: JsonField[];
  child_table?: string;
  /** json_flatten_child: the column that ties a child row to its parent. */
  parent_pk?: string;
  /** The step exactly as the server returned it, so keys this editor does not know survive a save. */
  raw?: SavedStep;
  /** Position in the saved list; transforms run in order. */
  order?: number;
}

export interface ColumnMeta {
  column_name: string;
  data_type: string;
  is_primary_key: boolean;
  is_nullable: boolean;
  is_json_candidate: boolean;
  transforms: TransformStep[];
}

export function makeStepId(): string {
  return Math.random().toString(36).slice(2, 8);
}

export const TRANSFORM_LABEL: Record<TransformType, string> = {
  cast: "Cast type",
  string_op: "String op",
  math_op: "Math",
  mask: "Mask",
  json_extract: "JSON extract",
  json_flatten_inline: "Flatten JSON (inline)",
  json_flatten_child: "Flatten JSON (child table)",
  expression: "SQL expression",
};

const TYPE_ALIASES: Record<string, TransformType> = {
  math: "math_op",
  flatten_inline: "json_flatten_inline",
  flatten_child_table: "json_flatten_child",
};

export const COLUMN_TYPES = ["string", "int", "long", "float", "double", "boolean", "timestamp", "date"];

/** Which writer runs the steps. Not every one of them can do every step. */
export type StepsRunBy = "lake" | "postgres" | "connect";

export const stepsRunBy = (destinationType: string | undefined, connector: unknown): StepsRunBy =>
  connector ? "connect" : destinationType === "postgres" || destinationType === "postgresql" ? "postgres" : "lake";

const TEXT_OPERATIONS = ["upper", "lower", "trim", "ltrim", "rtrim", "substring", "replace"];
export const textOperations = (by: StepsRunBy) => (by === "connect" ? TEXT_OPERATIONS : [...TEXT_OPERATIONS, "reverse"]);

/** What the workers can do. They store nothing for any other strategy. */
export const MASKS = [
  { value: "null", label: "Leave empty", detail: "Nothing is stored" },
  { value: "keyed_hash", label: "Hash with key", detail: "The same value always gives the same hash. It cannot be guessed without this installation's key" },
  { value: "token", label: "Token", detail: "The same value always gives the same token, made with your key. Joins, counts and = work on it. Sums, ranges and searching inside the text do not. Chosen people can turn it back under AI access, Tokens" },
  { value: "hash", label: "Hash", detail: "SHA-256 without a key. Phone numbers, mail addresses and other short values can be guessed from it" },
  { value: "last4", label: "Keep the last 4", detail: "Values of 4 characters or fewer are not masked" },
  { value: "first4", label: "Keep the first 4", detail: "Values of 4 characters or fewer are not masked" },
  { value: "email", label: "Email", detail: "Keeps the first letter and the domain" },
];

/** Settings older versions saved that no worker reads. */
const UNUSED_KEYS = ["language", "keep_original", "array_path"];

const normalizeType = (type: string): TransformType => TYPE_ALIASES[type] ?? (type as TransformType);

/** Inverse of the serialisation in `buildTransformSpec`: saved step -> editor state. */
export function parseTransformStep(raw: SavedStep, order: number): TransformStep {
  const params = { ...(raw.params ?? {}) };
  if (raw.json_path !== undefined) params.json_path = raw.json_path;
  return {
    id: raw.id ?? makeStepId(),
    type: normalizeType(raw.type),
    output_column: raw.output_column ?? raw.column ?? "",
    to_type: raw.to_type,
    op: raw.op,
    params,
    strategy: raw.strategy && !MASKS.some((m) => m.value === raw.strategy) ? "null" : raw.strategy,
    expression: raw.expression,
    fields: Object.entries(raw.json_schema ?? {}).map(([name, type]) => ({ name, type: String(type) })),
    child_table: raw.child_table,
    parent_pk: raw.parent_pk,
    raw,
    order,
  };
}

/**
 * Sort saved steps into the editor's buckets. Steps whose column is not in `columnNames`
 * (column dropped, or the source schema is unavailable) are returned as `orphans` and
 * must be passed back to `buildTransformSpec` so they are not lost on save.
 */
export function splitSavedSteps(
  overrides: Record<string, unknown> | null | undefined,
  columnNames: string[],
) {
  const known = new Set(columnNames);
  const byColumn = new Map<string, TransformStep[]>();
  const orphans: TransformStep[] = [];
  extractTransformSteps(overrides).forEach((raw, order) => {
    const step = parseTransformStep(raw, order);
    if (!raw.column || !known.has(raw.column)) {
      orphans.push(step);
      return;
    }
    byColumn.set(raw.column, [...(byColumn.get(raw.column) ?? []), step]);
  });
  return { byColumn, orphans };
}

export function buildTransformSpec(
  columns: ColumnMeta[],
  orphans: TransformStep[] = [],
): { transforms: SavedStep[] } | undefined {
  const steps: { order: number; step: SavedStep }[] = [];
  const NEW = Number.MAX_SAFE_INTEGER;

  for (const col of columns) {
    for (const t of col.transforms) {
      const step: SavedStep = {
        ...(t.raw ?? {}),
        id: t.id,
        type: t.raw && normalizeType(t.raw.type) === t.type ? t.raw.type : t.type,
        column: col.column_name,
        output_column: t.output_column || col.column_name,
      };
      for (const key of UNUSED_KEYS) delete step[key];
      if (t.type === "cast") step.to_type = t.to_type || "string";
      if (t.type === "string_op") {
        step.op = t.op || "upper";
        step.params = t.params || {};
      }
      if (t.type === "math_op") step.expression = t.expression || "";
      if (t.type === "mask") step.strategy = t.strategy || "last4";
      if (t.type === "expression") step.expression = t.expression || "";
      if (t.type === "json_flatten_inline") {
        step.json_schema = Object.fromEntries(
          (t.fields ?? []).filter((f) => f.name.trim()).map((f) => [f.name.trim(), f.type]),
        );
      }
      if (t.type === "json_flatten_child") {
        step.child_table = t.child_table || `${col.column_name}_items`;
        step.parent_pk = t.parent_pk || columns.find((c) => c.is_primary_key)?.column_name || "id";
      }
      if (t.type === "json_extract") step.json_path = String(t.params?.json_path || "$");
      steps.push({ order: t.order ?? NEW, step });
    }
  }

  for (const orphan of orphans) {
    if (orphan.raw) steps.push({ order: orphan.order ?? NEW, step: orphan.raw });
  }

  if (steps.length === 0) return undefined;
  // Array.sort is stable, so new steps keep their on-screen order after the saved ones.
  return { transforms: steps.sort((a, b) => a.order - b.order).map((s) => s.step) };
}

export function countStreamTransforms(columns: ColumnMeta[]): number {
  return columns.reduce((sum, c) => sum + c.transforms.length, 0);
}

/** Extract flat transform steps from either `{ transforms: [...] }` or per-column legacy overrides. */
export function extractTransformSteps(overrides: Record<string, unknown> | null | undefined): SavedStep[] {
  if (!overrides || typeof overrides !== "object") return [];
  if (Array.isArray(overrides.transforms)) return overrides.transforms;
  const out: SavedStep[] = [];
  for (const [col, val] of Object.entries(overrides)) {
    if (!val || typeof val !== "object") continue;
    const steps = (val as { transforms?: SavedStep[] }).transforms;
    if (Array.isArray(steps)) out.push(...steps.map((s) => ({ column: col, ...s })));
  }
  return out;
}
