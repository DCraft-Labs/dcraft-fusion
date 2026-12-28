import { useRef, useState } from "react";
import { api } from "@/lib/api";
import { TransformCheckDialog, type CheckAnswer } from "./TransformCheckDialog";

/** What a save would send, for a table that is copied (`stream_id`) or a new one. */
type TableChange = Record<string, unknown> & { stream_id?: string };

/**
 * Tries changes of a running connection on rows of the source before they are saved.
 *
 * `agree` resolves to true when everything passed or the person said yes to what was found, and to
 * false when the changes must not be saved. The server refuses a save without it.
 */
export function useTransformCheck(connectionId: string | undefined) {
  const [found, setFound] = useState<CheckAnswer[]>([]);
  const [open, setOpen] = useState(false);
  const answer = useRef<((yes: boolean) => void) | null>(null);

  const decide = (yes: boolean) => {
    setOpen(false);
    answer.current?.(yes);
    answer.current = null;
  };

  const agree = async (changes: TableChange[]): Promise<boolean> => {
    const asking: CheckAnswer[] = [];
    for (const change of changes) {
      const { data } = await api.post<CheckAnswer>("/contracts/transform-checks", { connection_id: connectionId, ...change });
      if (data.status === "needs_person" || data.status === "refused") asking.push(data);
    }
    if (!asking.length) return true;
    setFound(asking);
    setOpen(true);
    if (!(await new Promise<boolean>((resolve) => (answer.current = resolve)))) return false;
    for (const { check_id } of asking) await api.post(`/contracts/transform-checks/${check_id}/confirm`);
    return true;
  };

  return { agree, dialog: <TransformCheckDialog found={found} open={open} onDecide={decide} /> };
}
