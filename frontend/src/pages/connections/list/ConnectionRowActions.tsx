import { useNavigate } from "react-router-dom";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { MoreHorizontal, Pause, Pencil, Play, RefreshCw, Trash2 } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { useCopyAgain } from "@/pages/platform/capture/api";
import type { Connection } from "./columns";

export function ConnectionRowActions({ conn, onDelete }: { conn: Connection; onDelete: () => void }) {
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const refresh = () => queryClient.invalidateQueries({ queryKey: ["connections"] });

  const pauseMutation = useMutation({
    mutationFn: () => api.post(`/connections/${conn.connection_id}/pause`),
    onSuccess: () => {
      refresh();
      notify.success("Connection paused");
    },
    onError: (err) => notify.error("Could not pause connection", { description: formatApiDetail(err) }),
  });

  const resumeMutation = useMutation({
    mutationFn: () => api.post(`/connections/${conn.connection_id}/resume`),
    onSuccess: () => {
      refresh();
      notify.success("Connection resumed");
    },
    onError: (err) => notify.error("Could not resume connection", { description: formatApiDetail(err) }),
  });

  const activateMutation = useMutation({
    mutationFn: () => api.post(`/connections/${conn.connection_id}/activate`),
    onSuccess: () => {
      refresh();
      notify.success("Connection activated");
    },
    onError: (err) => notify.error("Could not activate connection", { description: formatApiDetail(err) }),
  });

  const syncMutation = useMutation({
    mutationFn: () => api.post(`/connections/${conn.connection_id}/trigger-sync`),
    onSuccess: () => {
      refresh();
      notify.success("Asked the capture workers to copy this connection");
    },
    onError: (err) => notify.error("Could not restart streaming", { description: formatApiDetail(err) }),
  });

  const copyAgain = useCopyAgain(conn.connection_id);

  const isActive = conn.status === "active" || conn.status === "running";
  const isPaused = conn.status === "paused";
  const isDraftOrInactive = conn.status === "draft" || conn.status === "inactive";

  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button variant="ghost" size="icon-sm" aria-label={`Actions for ${conn.connection_name}`}>
          <MoreHorizontal />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="min-w-44">
        {isActive && (
          <DropdownMenuItem
            disabled={pauseMutation.isPending}
            onSelect={() => pauseMutation.mutate()}
          >
            <Pause />
            Pause
          </DropdownMenuItem>
        )}
        {isPaused && (
          <DropdownMenuItem
            disabled={resumeMutation.isPending}
            onSelect={() => resumeMutation.mutate()}
          >
            <Play />
            Resume
          </DropdownMenuItem>
        )}
        {conn.status === "completed" && (
          <DropdownMenuItem disabled={copyAgain.isPending} onSelect={() => copyAgain.mutate(undefined, { onSuccess: refresh })}>
            <Play />
            Copy again
          </DropdownMenuItem>
        )}
        {isDraftOrInactive && (
          <DropdownMenuItem
            disabled={activateMutation.isPending}
            onSelect={() => activateMutation.mutate()}
          >
            <Play />
            Activate
          </DropdownMenuItem>
        )}
        {isActive && (
          <DropdownMenuItem
            disabled={syncMutation.isPending}
            onSelect={() => syncMutation.mutate()}
          >
            <RefreshCw />
            Restart streaming
          </DropdownMenuItem>
        )}
        <DropdownMenuItem onSelect={() => navigate(`/connections/${conn.connection_id}/edit`)}>
          <Pencil />
          Edit
        </DropdownMenuItem>
        <DropdownMenuSeparator />
        <DropdownMenuItem destructive onSelect={() => onDelete()}>
          <Trash2 />
          Delete
        </DropdownMenuItem>
      </DropdownMenuContent>
    </DropdownMenu>
  );
}
