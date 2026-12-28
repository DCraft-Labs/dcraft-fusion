import { api } from "@/lib/api";
import type { StreamRecord } from "@/lib/records";

const NAME_FIELD = {
  connections: "connection_name",
  sources: "source_name",
  destinations: "destination_name",
} as const;

/**
 * Delete a record a wizard saved and no longer needs.
 *
 * The API soft-deletes, but the database keeps names unique across deleted rows too, so the
 * record is renamed first; otherwise recreating it under the same name fails.
 */
export async function discardRecord(kind: keyof typeof NAME_FIELD, id: string, name: string) {
  const field = NAME_FIELD[kind];
  const freed = `${name.slice(0, 200)} (discarded ${Date.now()})`;
  await api.patch(`/${kind}/${id}`, { [field]: freed }).catch(() => {});
  try {
    await api.delete(`/${kind}/${id}`);
  } catch (err) {
    await api.patch(`/${kind}/${id}`, { [field]: name }).catch(() => {});
    throw err;
  }
}

/** A PATCH keeps keys that are left out, so a setting the user cleared has to be sent as null. */
export function nullBlanks(settings: Record<string, unknown>): Record<string, unknown> {
  return Object.fromEntries(Object.entries(settings).map(([k, v]) => [k, v === undefined || v === "" ? null : v]));
}

interface DraftStream {
  source_table_name: string;
  source_schema_name: string | null;
  [key: string]: unknown;
}

export interface ConnectionPayload {
  connection_name: string;
  source_id: string;
  destination_id: string;
  resource_limits: Record<string, unknown>;
  streams: DraftStream[];
  status: string;
}

/** `payload` is null while a save is in flight or has failed, which forces a full resync. */
export interface SavedDraft {
  id: string;
  name: string;
  payload: ConnectionPayload | null;
  sourceId: string;
  destinationId: string;
}

const streamKey = (s: { source_schema_name?: string | null; source_table_name?: string | null }) =>
  `${s.source_schema_name ?? ""}.${s.source_table_name ?? ""}`;

export async function listStreams(connectionId: string) {
  const all: StreamRecord[] = [];
  for (let page = 1; ; page++) {
    const { data } = await api.get(`/connections/${connectionId}/streams`, { params: { page, page_size: 200 } });
    const rows: StreamRecord[] = Array.isArray(data) ? data : (data?.streams ?? []);
    all.push(...rows);
    if (rows.length < 200) return all;
  }
}

/** Make the draft's streams match the wizard: remove, update, then add. */
async function syncStreams(connectionId: string, wanted: DraftStream[]) {
  const existing = new Map((await listStreams(connectionId)).map((s) => [streamKey(s), s]));
  const keep = new Set(wanted.map(streamKey));
  for (const [key, stream] of existing) {
    if (!keep.has(key)) await api.delete(`/connections/${connectionId}/streams/${stream.stream_id}`);
  }
  for (const stream of wanted) {
    const current = existing.get(streamKey(stream));
    if (!current) {
      await api.post(`/connections/${connectionId}/streams`, stream);
      continue;
    }
    await api.patch(`/connections/${connectionId}/streams/${current.stream_id}`, {
      destination_table_name: stream.destination_table_name,
      ...(stream.destination_schema_name ? { destination_schema_name: stream.destination_schema_name } : {}),
      ...("cursor_field" in stream ? { cursor_field: stream.cursor_field } : {}),
      primary_keys: stream.primary_keys,
      selected_columns: stream.selected_columns ?? null,
      column_mapping: stream.column_mapping ?? {},
      transform_steps: stream.transform_steps ?? {},
      is_enabled: true,
    });
  }
}

/**
 * Returns the ID of the draft.
 *
 * Create the wizard's draft connection, or bring the existing one up to date.
 *
 * The API cannot change a connection's source or destination, so those
 * replace the draft. `onChange` records progress so a retry after a failure is safe.
 */
export async function saveDraft(
  prev: SavedDraft | null,
  payload: ConnectionPayload,
  onChange: (draft: SavedDraft | null) => void,
): Promise<string> {
  const identity = {
    name: payload.connection_name,
    sourceId: payload.source_id,
    destinationId: payload.destination_id,
  };
  const replace =
    prev &&
    (prev.sourceId !== payload.source_id || prev.destinationId !== payload.destination_id);

  if (prev && !replace) {
    if (prev.payload && JSON.stringify(prev.payload) === JSON.stringify(payload)) return prev.id;
    onChange({ ...prev, payload: null });
    await syncStreams(prev.id, payload.streams);
    await api.patch(`/connections/${prev.id}`, {
      connection_name: payload.connection_name,
      resource_limits: payload.resource_limits,
    });
    onChange({ id: prev.id, ...identity, payload });
    return prev.id;
  }

  if (prev) {
    await discardRecord("connections", prev.id, prev.name);
    onChange(null);
  }
  const { data } = await api.post("/connections", payload);
  onChange({ id: data.connection_id, ...identity, payload });
  return data.connection_id;
}
