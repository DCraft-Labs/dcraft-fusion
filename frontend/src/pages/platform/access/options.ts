/** What happens when a tool changes, or when a text gives orders to the model. */
export type Check = "off" | "watch" | "block";

export interface AccessOptions {
  scan_new: boolean;
  scan_again_days: number;
  log_keep_days: number;
  tool_changes: Check;
  tool_answers: Check;
}

/** As the server reads them, with its defaults. */
export function accessOptions(options: Record<string, unknown> = {}): AccessOptions {
  const days = (v: unknown, usual: number) => (typeof v === "number" && Number.isInteger(v) && v >= 1 && v <= 3650 ? v : usual);
  const check = (v: unknown): Check => (v === "watch" || v === "block" ? v : "off");
  return {
    scan_new: options.scan_new !== false,
    scan_again_days: days(options.scan_again_days, 30),
    log_keep_days: days(options.log_keep_days, 365),
    tool_changes: check(options.tool_changes),
    tool_answers: check(options.tool_answers),
  };
}
