export function isLoadRunning(phase: string | undefined): boolean {
  return !!phase && !["idle", "n/a", "completed", "failed"].includes(phase);
}
