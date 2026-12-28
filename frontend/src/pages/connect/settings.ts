import { useState } from "react";
import type { ConnectField, Connector } from "./api";

/** What the server sends instead of a stored secret. */
export const HIDDEN = "********";

export type Settings = Record<string, unknown>;
/** Null stands for a saved secret that is to be removed. */
export type FormValues = Record<string, string | boolean | null>;

function initialValues(fields: ConnectField[], stored: Settings | null): FormValues {
  return Object.fromEntries(
    fields.map((f) => {
      if (f.secret) return [f.key, ""];
      const saved = stored?.[f.key];
      if (f.kind === "switch") return [f.key, Boolean(saved ?? f.default)];
      // A text that was left empty on purpose must not come back as its default.
      const fallback = !stored || f.kind === "choice" ? f.default : null;
      return [f.key, String(saved ?? fallback ?? "")];
    }),
  );
}

/** The value as the server stores it, null when nothing was entered. */
function typed(field: ConnectField, value: string | boolean | null): string | number | boolean | null {
  if (typeof value !== "string") return value;
  if (value.trim() === "") return null;
  return field.kind === "number" ? Number(value) : value;
}

/** The settings that say which server a key belongs to: `ssh_host` and `ssh_port` for `ssh_host_key`. */
export const serverOf = (f: ConnectField) => ({ host: f.key.replace(/_key$/, ""), port: f.key.replace(/host_key$/, "port") });

/**
 * The rules of the server (`connect_settings.seal`), so that a person sees them while typing.
 * The server checks everything again.
 */
export function inspect(connector: Connector, values: FormValues, stored: Settings | null) {
  const byKey = new Map(connector.fields.map((f) => [f.key, f]));
  const valueOf = (key: string) => {
    const field = byKey.get(key);
    return field ? typed(field, values[key]) : null;
  };
  const applies = (f: ConnectField, of: (key: string) => unknown) =>
    Object.entries(f.show_if ?? {}).every(([key, wanted]) => of(key) === wanted);
  const isShown = (f: ConnectField) => applies(f, valueOf);
  const shown = connector.fields.filter(isShown);

  const isMoved = (f: ConnectField) => {
    if (!(f.address || f.guards) || !stored) return false;
    if (f.secret) return isShown(f) && values[f.key] !== "";
    const before = (key: string) => stored[key] ?? byKey.get(key)?.default ?? null;
    return (isShown(f) ? valueOf(f.key) : null) !== (applies(f, before) ? before(f.key) : null);
  };
  const movedField = connector.fields.find(isMoved);
  const isSaved = (f: ConnectField) => f.secret && !!stored?.[f.key];
  const isRemoved = (f: ConnectField) => values[f.key] === null;
  /** Saved secrets that the server wants again, because they would go to another address, or to one that is checked differently. */
  const askAgain = movedField ? shown.filter((f) => isSaved(f) && !isRemoved(f)) : [];

  const errors: Record<string, string> = {};
  for (const f of shown) {
    const value = valueOf(f.key);
    if (value === null) {
      if (askAgain.includes(f)) errors[f.key] = "The address, or how it is checked, changed. Enter this again.";
      else if (f.required && !isSaved(f)) errors[f.key] = f.kind === "choice" ? `Choose ${f.label}.` : f.kind === "host_key" ? "Read the key of the server and confirm it." : `Enter ${f.label}.`;
    } else if (f.kind === "number" && !Number.isFinite(value)) errors[f.key] = "Enter a number.";
  }

  /** New: only what is filled in. Changed: also what was emptied. An untouched secret is left out: null would remove it. */
  const settings: Settings = {};
  for (const f of shown) {
    const value = valueOf(f.key);
    if (value !== null || (stored && (!f.secret || isRemoved(f)))) settings[f.key] = value;
  }

  return { shown, movedField, askAgain, isSaved, isRemoved, errors, settings };
}

/** A form this long is split, so that what has to be filled in is not lost among what may be left alone. */
const LONG_FORM = 12;

/**
 * Splits the shown fields into those a person has to look at and those that have a good default. Whether a field is
 * in the second part depends on the field itself and on what was saved, never on what is being typed.
 */
export function splitFields(shown: ConnectField[], total: number, stored: Settings | null) {
  const changed = (f: ConnectField) => !f.secret && !!stored && stored[f.key] != null && stored[f.key] !== "" && stored[f.key] !== f.default;
  const main = shown.filter((f) => total <= LONG_FORM || f.required || f.secret || f.address || f.kind === "host_key" || f.show_if || changed(f));
  const more = shown.filter((f) => !main.includes(f));
  // One or two fields are not worth a fold.
  return more.length > 2 ? { main, more } : { main: shown, more: [] };
}

export function useSystemForm(connector: Connector, saved: { name: string; settings: Settings } | null) {
  const [stored, setStored] = useState(saved);
  const [name, setName] = useState(saved?.name ?? "");
  const [values, setValues] = useState(() => initialValues(connector.fields, saved?.settings ?? null));
  const [tried, setTried] = useState(false);

  const view = inspect(connector, values, stored?.settings ?? null);
  const nameError = name.trim() ? undefined : "Enter a name.";
  const clean = initialValues(connector.fields, stored?.settings ?? null);

  return {
    connector,
    ...view,
    name,
    setName,
    nameError,
    values,
    setValue: (key: string, value: string | boolean | null) =>
      setValues((all) => {
        // Another SSH server has another key.
        const hostKey = connector.fields.find((f) => f.kind === "host_key" && [serverOf(f).host, serverOf(f).port].includes(key));
        return { ...all, [key]: value, ...(hostKey && { [hostKey.key]: "" }) };
      }),
    stored: stored?.settings ?? null,
    /** Whether to show errors: from the first attempt to save or check. */
    tried,
    /** True when it can be sent. Shows the errors otherwise. */
    attempt: () => {
      setTried(true);
      const ready = !nameError && Object.keys(view.errors).length === 0;
      // The first field with an error may be far above the button.
      if (!ready) requestAnimationFrame(() => document.querySelector<HTMLElement>('main [aria-invalid="true"]')?.focus());
      return ready;
    },
    dirty: name !== (stored?.name ?? "") || JSON.stringify(values) !== JSON.stringify(clean),
    /** Takes over what the server stored, which also empties the secret fields. */
    accept: (next: { name: string; settings: Settings }) => {
      setStored(next);
      setName(next.name);
      setValues(initialValues(connector.fields, next.settings));
      setTried(false);
    },
  };
}

export type SystemForm = ReturnType<typeof useSystemForm>;
