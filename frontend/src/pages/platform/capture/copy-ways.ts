import type { CopySettings, CopyWay } from "./api";

export const WAYS: { way: CopyWay; label: string; text: string }[] = [
  { way: "follow", label: "Everything, then the changes", text: "Copies all rows once and keeps the copy up to date." },
  { way: "once", label: "One full copy", text: "Copies all rows and stops. Start it again by hand or on a schedule; rows that are gone at the source then leave the copy." },
  { way: "changes", label: "Only changes from now on", text: "Leaves the first copy out." },
];

export const UNITS = { minutes: 1, hours: 60, days: 1440 } as const;
export type Unit = keyof typeof UNITS;

export const unitOf = (minutes: number): Unit => (minutes % UNITS.days === 0 ? "days" : minutes % UNITS.hours === 0 ? "hours" : "minutes");

/** What stands in the way of saving, or null. */
export function copyProblem(settings: CopySettings): string | null {
  if (settings.copy_mode !== "once" || settings.repeat_minutes === null) return null;
  if (!Number.isInteger(settings.repeat_minutes) || settings.repeat_minutes < 15) return "A copy can be repeated every 15 minutes at most.";
  if (settings.repeat_minutes > 366 * UNITS.days) return "A copy has to be repeated at least once a year.";
  return null;
}

/** One line for a summary. */
export function copyWords({ copy_mode, repeat_minutes }: CopySettings): string {
  const label = WAYS.find((w) => w.way === copy_mode)!.label;
  if (copy_mode !== "once" || !repeat_minutes) return label;
  const unit = unitOf(repeat_minutes);
  return `${label}, again every ${repeat_minutes / UNITS[unit]} ${unit}`;
}
