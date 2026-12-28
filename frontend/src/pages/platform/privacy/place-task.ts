import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import type { StatusKind } from "@/lib/status";
import { notify } from "@/lib/toast";
import type { Confirmation } from "./api-more";

export const TASK_STATE: Record<string, { kind: StatusKind; label: string }> = {
  open: { kind: "lagging", label: "Open" },
  look: { kind: "initial", label: "Looking" },
  looking: { kind: "initial", label: "Looking" },
  to_approve: { kind: "lagging", label: "Waits for approval" },
  erase: { kind: "initial", label: "Erasing" },
  erasing: { kind: "initial", label: "Erasing" },
  check: { kind: "initial", label: "Checking" },
  checking: { kind: "initial", label: "Checking" },
  send: { kind: "initial", label: "Sending" },
  waiting: { kind: "initial", label: "Waiting for it" },
  held: { kind: "degraded", label: "Stopped by a legal hold" },
  stuck: { kind: "failed", label: "Not reachable" },
};

export async function downloadTask(item: Confirmation) {
  try {
    const { data } = await api.get(`/privacy/confirmations/${item.privacy_confirmation_id}/task`);
    const url = URL.createObjectURL(new Blob([JSON.stringify(data, null, 2)], { type: "application/json" }));
    const link = document.createElement("a");
    link.href = url;
    link.download = `erase-task-${item.privacy_confirmation_id}.json`;
    link.click();
    URL.revokeObjectURL(url);
  } catch (err) {
    notify.error("That did not work", { description: formatApiDetail(err) });
  }
}
