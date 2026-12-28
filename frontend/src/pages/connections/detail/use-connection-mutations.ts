import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "react-router-dom";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";

export interface RetryMessage {
  kind: "success" | "error";
  text: string;
}

/** Every action the connection page can take on its connection. */
export function useConnectionMutations(id: string | undefined, setRetryMsg: (msg: RetryMessage) => void) {
  const navigate = useNavigate();
  const queryClient = useQueryClient();

  const invalidate = () => {
    queryClient.invalidateQueries({ queryKey: ["connections", id] });
    queryClient.invalidateQueries({ queryKey: ["connections", id, "stats"] });
  };

  const pauseMutation = useMutation({
    mutationFn: () => api.post(`/connections/${id}/pause`),
    onSuccess: () => {
      invalidate();
      notify.success("Connection paused");
    },
    onError: (err) => notify.error("Could not pause connection", { description: formatApiDetail(err) }),
  });

  const resumeMutation = useMutation({
    mutationFn: () => api.post(`/connections/${id}/resume`),
    onSuccess: () => {
      invalidate();
      notify.success("Connection resumed");
    },
    onError: (err) => notify.error("Could not resume connection", { description: formatApiDetail(err) }),
  });

  const activateMutation = useMutation({
    mutationFn: () => api.post(`/connections/${id}/activate`),
    onSuccess: () => {
      invalidate();
      notify.success("Connection activated");
    },
    onError: (err) => notify.error("Could not activate connection", { description: formatApiDetail(err) }),
  });

  const restartMutation = useMutation({
    mutationFn: () => api.post(`/connections/${id}/trigger-sync`),
    onSuccess: () => {
      invalidate();
      notify.success("Asked the capture workers to copy this connection");
    },
    onError: (err) => notify.error("Could not restart streaming", { description: formatApiDetail(err) }),
  });

  const retryInitialLoadMutation = useMutation({
    mutationFn: () => api.post(`/connections/${id}/retry-initial-load`),
    onSuccess: (res) => {
      const d = res.data ?? {};
      const msg = d.message ?? `Enqueued ${d.tasks_enqueued ?? 0} initial-load task(s).`;
      setRetryMsg({ kind: "success", text: msg });
      invalidate();
      queryClient.invalidateQueries({ queryKey: ["connections", id, "runs"] });
      queryClient.invalidateQueries({ queryKey: ["connections", id, "initial-load-progress"] });
    },
    onError: (err) => {
      setRetryMsg({ kind: "error", text: formatApiDetail(err) });
    },
  });

  const deleteMutation = useMutation({
    mutationFn: () => api.delete(`/connections/${id}`),
    onSuccess: () => {
      notify.success("Connection deleted");
      navigate("/connections");
    },
    onError: (err) => notify.error("Could not delete connection", { description: formatApiDetail(err) }),
  });

  const toggleStreamMutation = useMutation({
    mutationFn: ({ streamId, isEnabled }: { streamId: string; isEnabled: boolean }) =>
      api.patch(`/connections/${id}/streams/${streamId}`, { is_enabled: isEnabled }),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["connections", id, "streams"] });
      queryClient.invalidateQueries({ queryKey: ["connections", id, "streams-detail"] });
    },
    onError: (err) => notify.error("Could not update the table", { description: formatApiDetail(err) }),
  });

  return {
    pauseMutation,
    resumeMutation,
    activateMutation,
    restartMutation,
    retryInitialLoadMutation,
    deleteMutation,
    toggleStreamMutation,
  };
}
