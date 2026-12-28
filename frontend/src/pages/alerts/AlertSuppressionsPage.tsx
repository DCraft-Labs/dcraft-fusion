import { useRef, useState } from "react";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { BellOff, Plus } from "lucide-react";
import { api } from "@/lib/api";
import { toast } from "@/hooks/use-toast";
import { formatApiDetail } from "@/lib/api-errors";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Textarea } from "@/components/ui/textarea";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { StatusBadge } from "@/components/ui/status-badge";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { Dialog, DialogContent, DialogHeader, DialogTitle, DialogDescription, DialogBody, DialogFooter } from "@/components/ui/dialog";
import { Select, SelectTrigger, SelectValue, SelectContent, SelectItem } from "@/components/ui/select";
import { cn } from "@/lib/utils";
import { AlertsSubnav } from "./components/AlertsSubnav";
import { QueryError } from "./components/QueryError";
import { CARD_FOCUS } from "./components/alert-options";
import { fetchAllPages, useLookup, useRules, type Suppression } from "./components/api";
import {
  buildSuppressionPayload,
  emptySuppressionForm,
  validateSuppression,
  type SuppressionForm,
} from "./components/payloads";
import { formatExact } from "@/lib/relative";

const DAYS = ["Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"];

function suppressionState(s: Suppression): { kind: "healthy" | "initial" | "paused"; label: string } {
  const now = new Date();
  if (!s.is_active) return { kind: "paused", label: "Disabled" };
  if (new Date(s.end_time) < now) return { kind: "paused", label: "Expired" };
  if (new Date(s.start_time) > now) return { kind: "initial", label: "Scheduled" };
  return { kind: "healthy", label: "Active" };
}

function formatWindow(s: Suppression): string {
  const range = `${formatExact(s.start_time)} – ${formatExact(s.end_time)}`;
  if (!s.is_recurring) return range;
  const p = s.recurrence_pattern;
  const times = [p?.start_time, p?.end_time].filter(Boolean).join("–");
  return [(p?.days ?? []).join(", "), times, `(${range})`].filter(Boolean).join(" ") || range;
}

export function AlertSuppressionsPage() {
  const queryClient = useQueryClient();
  const [open, setOpen] = useState(false);
  const [confirming, setConfirming] = useState(false);
  const created = useRef(false);
  const [submitted, setSubmitted] = useState(false);
  const [form, setForm] = useState<SuppressionForm>(() => emptySuppressionForm());
  const set = (patch: Partial<SuppressionForm>) => setForm((prev) => ({ ...prev, ...patch }));

  const {
    data: suppressions,
    isError,
    error,
    refetch,
  } = useQuery({
    queryKey: ["alerts", "suppressions"],
    queryFn: () => fetchAllPages<Suppression>("/alerts/suppressions", "suppressions"),
  });

  const rules = useRules();
  const connections = useLookup("connection");
  const ruleName = (id: string) => rules.data?.find((r) => r.rule_id === id)?.rule_name ?? id;

  const formatScope = (s: Suppression): string => {
    if (s.scope_type === "connection") return `Connection: ${(s.connection_ids ?? []).map(connections.nameOf).join(", ")}`;
    if (s.scope_type === "rule") return `Rule: ${(s.rule_ids ?? []).map(ruleName).join(", ")}`;
    return "All alerts";
  };

  const endMutation = useMutation({
    mutationFn: (id: string) => api.patch(`/alerts/suppressions/${id}`, { is_active: false }),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["alerts", "suppressions"] }),
    onError: (err) =>
      toast({ title: "Couldn't end the suppression", description: formatApiDetail(err), variant: "destructive" }),
  });

  const createMutation = useMutation({
    mutationFn: () => api.post("/alerts/suppressions", buildSuppressionPayload(form)),
    onSuccess: () => {
      created.current = true;
      queryClient.invalidateQueries({ queryKey: ["alerts", "suppressions"] });
    },
  });

  const openForm = () => {
    createMutation.reset();
    setSubmitted(false);
    setForm(emptySuppressionForm());
    setOpen(true);
  };

  const review = () => {
    setSubmitted(true);
    if (Object.keys(validateSuppression(form)).length > 0) return;
    createMutation.reset();
    created.current = false;
    setOpen(false);
    setConfirming(true);
  };

  const errors = submitted ? validateSuppression(form) : {};
  const fieldError = (key: string) =>
    errors[key] ? <p className="text-xs text-destructive">{errors[key]}</p> : null;

  const toggleDay = (day: string) =>
    setForm((prev) => ({
      ...prev,
      days: prev.days.includes(day) ? prev.days.filter((d) => d !== day) : [...prev.days, day],
    }));

  const scopeQuery = form.scope_type === "rule" ? rules : connections;
  const scopeOptions =
    form.scope_type === "rule"
      ? (rules.data ?? []).map((r) => ({ id: r.rule_id, name: r.rule_name }))
      : connections.options;

  const columns: DataTableColumn<Suppression>[] = [
    {
      id: "name",
      header: "Suppression",
      mobile: "primary",
      sortable: true,
      sortValue: (s) => s.suppression_name,
      cell: (s) => <span className="font-medium">{s.suppression_name}</span>,
    },
    {
      id: "scope",
      header: "Scope",
      mobile: "secondary",
      cell: (s) => <span className="text-muted-foreground">{formatScope(s)}</span>,
    },
    {
      id: "window",
      header: "Window",
      mobile: "secondary",
      cell: (s) => <span className="num text-muted-foreground">{formatWindow(s)}</span>,
    },
    {
      id: "status",
      header: "Status",
      width: "120px",
      mobile: "status",
      cell: (s) => {
        const st = suppressionState(s);
        return <StatusBadge kind={st.kind} label={st.label} size="sm" />;
      },
    },
  ];

  return (
    <Page>
      <PageHeader
        title="Alert suppressions"
        description="Alerts are still listed while a suppression applies, but nobody is told. An alert that is still open afterwards is sent then."
        actions={
          <Button onClick={openForm}>
            <Plus />
            Create suppression
          </Button>
        }
      />
      <AlertsSubnav />

      {isError && <QueryError what="suppressions" error={error} onRetry={() => refetch()} stale={!!suppressions} />}

      {(suppressions || !isError) && (
        <DataTable
          caption="Alert suppressions"
          data={suppressions ?? []}
          columns={columns}
          rowKey={(s) => s.suppression_id}
          rowActions={(s) =>
            s.is_active && new Date(s.end_time) > new Date() ? (
              <Button
                size="xs"
                variant="outline"
                disabled={endMutation.isPending}
                aria-label={`End ${s.suppression_name} now`}
                onClick={() => endMutation.mutate(s.suppression_id)}
              >
                End now
              </Button>
            ) : null
          }
          loading={!suppressions}
          empty={
            <EmptyState
              variant="plain"
              icon={<BellOff />}
              title="No suppressions yet"
              description="Create a suppression to silence notifications for everything, one connection, or one rule during a time window."
              action={
                <Button onClick={openForm}>
                  <Plus />
                  Create suppression
                </Button>
              }
            />
          }
        />
      )}

      <Dialog open={open} onOpenChange={setOpen}>
        <DialogContent className="max-w-lg">
          <DialogHeader>
            <DialogTitle>Create suppression</DialogTitle>
            <DialogDescription>Silence matching alerts for a one-time or recurring window.</DialogDescription>
          </DialogHeader>

          <DialogBody className="space-y-4">
            <div className="space-y-1.5">
              <Label htmlFor="sup-name" required>Name</Label>
              <Input
                id="sup-name"
                value={form.name}
                onChange={(e) => set({ name: e.target.value })}
                placeholder="Weekend database maintenance"
                maxLength={255}
                aria-invalid={!!errors.name}
              />
              {fieldError("name")}
            </div>

            <div className="space-y-2">
              <Label htmlFor="sup-scope">Scope</Label>
              <Select value={form.scope_type} onValueChange={(v) => set({ scope_type: v, scope_id: "" })}>
                <SelectTrigger id="sup-scope"><SelectValue /></SelectTrigger>
                <SelectContent>
                  <SelectItem value="all">All alerts</SelectItem>
                  <SelectItem value="connection">Specific connection</SelectItem>
                  <SelectItem value="rule">Specific rule</SelectItem>
                </SelectContent>
              </Select>

              {form.scope_type !== "all" && (
                <div className="space-y-1.5">
                  <Label htmlFor="sup-scope-id" required>{form.scope_type === "rule" ? "Rule" : "Connection"}</Label>
                  {scopeQuery.isError && (
                    <QueryError
                      what={`${form.scope_type}s`}
                      error={scopeQuery.error}
                      onRetry={() => scopeQuery.refetch()}
                    />
                  )}
                  <Select value={form.scope_id} onValueChange={(v) => set({ scope_id: v })}>
                    <SelectTrigger id="sup-scope-id" aria-invalid={!!errors.scope_id}>
                      <SelectValue placeholder={`Select ${form.scope_type}`} />
                    </SelectTrigger>
                    <SelectContent>
                      {scopeOptions.map((o) => (
                        <SelectItem key={o.id} value={o.id}>{o.name}</SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                  {fieldError("scope_id")}
                </div>
              )}
            </div>

            <fieldset className="space-y-2">
              <legend className="text-ui font-medium text-foreground">Time window</legend>
              <div className="grid grid-cols-2 gap-1.5">
                {[
                  { value: false, label: "One-time" },
                  { value: true, label: "Recurring" },
                ].map((opt) => {
                  const checked = form.recurring === opt.value;
                  return (
                    <label
                      key={opt.label}
                      className={cn(
                        CARD_FOCUS,
                        "flex h-9 cursor-pointer items-center justify-center rounded-md border text-ui font-medium transition-colors",
                        checked
                          ? "border-primary bg-primary/12 text-foreground"
                          : "border-border-strong bg-surface-1 text-muted-foreground hover:text-foreground",
                      )}
                    >
                      <input
                        type="radio"
                        name="window_type"
                        checked={checked}
                        onChange={() => set({ recurring: opt.value })}
                        className="sr-only"
                      />
                      {opt.label}
                    </label>
                  );
                })}
              </div>
            </fieldset>

            <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
              <div className="space-y-1.5">
                <Label htmlFor="sup-start" required>{form.recurring ? "Repeat from" : "Start"}</Label>
                <Input
                  id="sup-start"
                  type="datetime-local"
                  value={form.start_at}
                  onChange={(e) => set({ start_at: e.target.value })}
                  aria-invalid={!!errors.start_at}
                />
                {fieldError("start_at")}
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="sup-end" required>{form.recurring ? "Repeat until" : "End"}</Label>
                <Input
                  id="sup-end"
                  type="datetime-local"
                  value={form.end_at}
                  min={form.start_at}
                  onChange={(e) => set({ end_at: e.target.value })}
                  aria-invalid={!!errors.end_at}
                />
                {fieldError("end_at")}
              </div>
            </div>

            {form.recurring && (
              <div className="space-y-3">
                <fieldset className="space-y-1.5">
                  <legend className="text-ui font-medium text-foreground">Days</legend>
                  <div className="flex flex-wrap gap-1.5">
                    {DAYS.map((day) => {
                      const checked = form.days.includes(day);
                      return (
                        <label
                          key={day}
                          className={cn(
                            CARD_FOCUS,
                            "flex h-8 min-w-11 cursor-pointer items-center justify-center rounded-md border px-2 text-xs font-medium transition-colors",
                            checked
                              ? "border-primary bg-primary/12 text-foreground"
                              : "border-border-strong bg-surface-1 text-muted-foreground hover:text-foreground",
                          )}
                        >
                          <input type="checkbox" checked={checked} onChange={() => toggleDay(day)} className="sr-only" />
                          {day}
                        </label>
                      );
                    })}
                  </div>
                  {fieldError("days")}
                </fieldset>
                <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
                  <div className="space-y-1.5">
                    <Label htmlFor="sup-rstart">Daily start time</Label>
                    <Input
                      id="sup-rstart"
                      type="time"
                      value={form.daily_start}
                      onChange={(e) => set({ daily_start: e.target.value })}
                    />
                  </div>
                  <div className="space-y-1.5">
                    <Label htmlFor="sup-rend">Daily end time</Label>
                    <Input
                      id="sup-rend"
                      type="time"
                      value={form.daily_end}
                      onChange={(e) => set({ daily_end: e.target.value })}
                    />
                  </div>
                </div>
                {fieldError("daily")}
              </div>
            )}

            <div className="space-y-1.5">
              <Label htmlFor="sup-reason" optional>Reason</Label>
              <Textarea
                id="sup-reason"
                value={form.reason}
                onChange={(e) => set({ reason: e.target.value })}
                placeholder="Why alerts are silenced during this window"
              />
            </div>
          </DialogBody>

          <DialogFooter>
            <Button variant="outline" onClick={() => setOpen(false)}>Cancel</Button>
            <Button onClick={review}>Create suppression</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <ConfirmDialog
        open={confirming}
        onOpenChange={(next) => {
          setConfirming(next);
          // Cancelling goes back to the form with its values intact.
          if (!next && !created.current) setOpen(true);
        }}
        title="Suppress alerts?"
        description={
          confirming
            ? `${
                form.scope_type === "all"
                  ? "All alerts"
                  : `Alerts for ${form.scope_type} "${
                      form.scope_type === "rule" ? ruleName(form.scope_id) : connections.nameOf(form.scope_id)
                    }"`
              } will be silenced ${form.recurring ? "on the selected days " : ""}from ${formatExact(form.start_at)} to ${formatExact(form.end_at)}.`
            : undefined
        }
        confirmLabel="Suppress alerts"
        onConfirm={() => createMutation.mutateAsync()}
      >
        {createMutation.isError && (
          <InlineAlert tone="error" title="Couldn't create suppression">
            {formatApiDetail(createMutation.error)}
          </InlineAlert>
        )}
      </ConfirmDialog>
    </Page>
  );
}
