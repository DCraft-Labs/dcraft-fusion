import { useCapturedType } from "@/pages/monitoring/components/live";
import { useState } from "react";
import { useNavigate } from "react-router-dom";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { readsHistoryOnly } from "@/pages/connectors/components/connector-meta";
import { findConnector, settingsOf, useConnectTypes } from "@/pages/connect/api";
import { useWhenChanged } from "@/hooks/use-when-changed";
import { api, fetchList } from "@/lib/api";
import { Button } from "@/components/ui/button";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Stepper, type StepperStep } from "@/components/ui/stepper";
import { WizardFooter } from "@/components/ui/wizard-footer";
import { discardRecord, saveDraft, type SavedDraft } from "./components/drafts";
import { useUnsavedGuard } from "./components/unsaved-guard";
import { AdmissionStep } from "./wizard/AdmissionStep";
import { ConfigStep } from "./wizard/ConfigStep";
import { DestinationStep, SourceStep } from "./wizard/EndpointSteps";
import { ReviewStep } from "./wizard/ReviewStep";
import { useChoiceRule } from "./components/column-choice";
import { StreamsStep } from "./wizard/StreamsStep";
import { DEFAULT_COPY, saveCopySettings, useNotPossible } from "@/pages/platform/capture/api";
import { copyProblem } from "@/pages/platform/capture/copy-ways";
import { stepsRunBy } from "./components/transform-steps";
import {
  buildConnectionPayload,
  getDestType,
  getSourceType,
  INITIAL_CONFIG,
  streamProblem,
  toStream,
  type AdmissionMode,
  type StreamConfig,
} from "./wizard/model";
import type { DestinationRecord, SourceRecord, TableRecord } from "@/lib/records";

const STEPS: StepperStep[] = [
  { id: "source", label: "Source" },
  { id: "destination", label: "Destination" },
  { id: "streams", label: "Streams" },
  { id: "config", label: "Configuration" },
  { id: "admission", label: "Admission" },
  { id: "review", label: "Review" },
];

export function CreateConnectionWizard() {
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const [step, setStep] = useState(0);
  const [sourceId, setSourceId] = useState("");
  const [tableSearch, setTableSearch] = useState("");
  const [destinationId, setDestinationId] = useState("");
  const [streamConfigs, setStreamConfigs] = useState<StreamConfig[]>([]);
  const [activateImmediately, setActivateImmediately] = useState(true);
  // Draft connection is saved when leaving Config so admission-preview has a connection_id.
  const [draft, setDraft] = useState<SavedDraft | null>(null);
  const draftConnectionId = draft?.id ?? null;
  const [selectedMode, setSelectedMode] = useState<string>("");
  const [config, setConfig] = useState(INITIAL_CONFIG);
  const [copy, setCopy] = useState(DEFAULT_COPY);

  const { data: sources = [], isLoading: sourcesLoading, error: sourcesError, refetch: refetchSources } = useQuery<SourceRecord[]>({
    queryKey: ["sources"],
    queryFn: () => fetchList("/sources", "sources"),
  });
  const { data: destinations = [], isLoading: destsLoading, error: destsError, refetch: refetchDests } = useQuery<DestinationRecord[]>({
    queryKey: ["destinations"],
    queryFn: () => fetchList("/destinations", "destinations"),
    select: (all) => all.filter((d) => !readsHistoryOnly(d)),
  });
  const { data: types, isLoading: typesLoading } = useConnectTypes();
  const { data: availableStreamsPage, isFetching: streamsLoading } = useQuery({
    queryKey: ["sources", sourceId, "schemas", tableSearch],
    queryFn: async () => {
      const res = await api.get(`/sources/${sourceId}/schemas`, {
        params: { page: 1, page_size: 200, search: tableSearch || undefined },
      });
      const tables: TableRecord[] = res.data?.tables ?? [];
      return { tables, total: res.data?.total ?? tables.length };
    },
    enabled: !!sourceId && step >= 2 && !typesLoading,
  });

  const selectedSource = sources.find((s) => s.source_id === sourceId);
  const selectedDest = destinations.find((d) => d.destination_id === destinationId);
  const choiceRule = useChoiceRule(sourceId, destinationId);
  const notPossible = useNotPossible(sourceId, destinationId);
  const captured = useCapturedType(getSourceType(selectedSource));
  const sourceConnector = findConnector(types, "source", getSourceType(selectedSource));
  const destConnector = settingsOf(selectedDest) ? findConnector(types, "destination", getDestType(selectedDest)) : undefined;
  const needsCursor = !!sourceConnector?.cursor && sourceConnector.cursor !== "none";

  const availableStreams = availableStreamsPage?.tables ?? [];

  /** Adds newly found tables and keeps what was already chosen. */
  const mergeFound = () =>
    setStreamConfigs((prev) => {
      const key = (s: { schema_name?: string; name: string }) => `${s.schema_name ?? ""}.${s.name}`;
      const found = availableStreams.map((t) => toStream(t, sourceConnector));
      const fresh = new Map(found.map((s) => [key(s), s]));
      const existing = new Set(prev.map(key));
      const kept = prev.map((s) => (s.columns.length > 0 ? s : { ...s, columns: fresh.get(key(s))?.columns ?? [] }));
      return [...kept, ...found.filter((s) => !existing.has(key(s)))];
    });

  // `step` and the list length matter too: a source picked again is served from cache.
  useWhenChanged([availableStreamsPage, step, streamConfigs.length], () => {
    if (step < 2 || !availableStreams.length) return;
    mergeFound();
  });

  const selectedStreams = streamConfigs.filter((s) => s.selected);

  const {
    data: admissionPreview,
    isFetching: admissionLoading,
    error: admissionError,
  } = useQuery({
    queryKey: ["connections", draftConnectionId, "admission-preview"],
    queryFn: () =>
      api.post(`/connections/${draftConnectionId}/admission-preview`, {}).then((r) => r.data),
    enabled: step === 4 && !!draftConnectionId,
  });
  const admissionModes: AdmissionMode[] = admissionPreview?.modes ?? [];

  const admissionConfirmMutation = useMutation({
    mutationFn: () =>
      api
        .post(`/connections/${draftConnectionId}/admission-confirm`, { mode: selectedMode })
        .then((r) => r.data as { reserved: boolean; reason?: string }),
  });

  const { bypass, dialog: leaveDialog } = useUnsavedGuard(
    !!sourceId,
    draft
      ? {
          title: "Leave without finishing?",
          description: `"${draft.name}" is saved as a draft connection. Keep it to find it in the Connections list, or delete it. Changes made since it was saved are lost.`,
          leaveLabel: "Keep draft",
          discard: { label: "Delete draft", run: () => discardRecord("connections", draft.id, draft.name) },
        }
      : { title: "Discard this connection?", description: "Nothing has been saved yet." },
  );

  const saveDraftMutation = useMutation({
    mutationFn: async () => {
      const saved = await saveDraft(draft, buildConnectionPayload(config, sourceId, destinationId, selectedStreams, needsCursor), setDraft);
      await saveCopySettings(saved, copy);
    },
    onSuccess: () => {
      queryClient.removeQueries({ predicate: (q) => q.queryKey[2] === "admission-preview" });
      queryClient.invalidateQueries({ queryKey: ["connections"] });
      admissionConfirmMutation.reset();
      activateMutation.reset();
      setStep(4);
    },
  });

  const openConnection = () => bypass(() => navigate(`/connections/${draftConnectionId}`));

  const activateMutation = useMutation({
    mutationFn: () => api.post(`/connections/${draftConnectionId}/activate`, {}),
    onSuccess: openConnection,
  });

  const isIcebergDestination =
    getDestType(selectedDest) === "iceberg" ||
    selectedDest?.config?.catalog_type != null ||
    selectedDest?.connection_config?.catalog_type != null;

  const fittingModes = admissionModes.filter((m) => m.fits);
  const blockedReason = (() => {
    if (step === 0 && !sourceId) return "Select a source to continue.";
    if (step === 1 && !destinationId) return "Select a destination to continue.";
    if (step === 2) return streamProblem(selectedStreams, sourceConnector);
    if (step === 3 && !config.name.trim()) return "Enter a connection name to continue.";
    if (step === 3) return notPossible?.[copy.copy_mode] ?? copyProblem(copy);
    if (step === 4 && !fittingModes.some((m) => m.mode === selectedMode)) {
      if (admissionLoading) return "Checking available capacity…";
      return fittingModes.length === 0
        ? "No speed mode fits the available capacity right now."
        : "Choose an admission mode to continue.";
    }
    return null;
  })();

  const handlePrimary = () => {
    const lastStep = STEPS.length - 1;
    if (step === 3) {
      saveDraftMutation.mutate();
      return;
    }
    if (step < lastStep) {
      setStep(step + 1);
      return;
    }
    if (activateImmediately) {
      admissionConfirmMutation.mutate(undefined, {
        onSuccess: (data) => {
          if (data.reserved) activateMutation.mutate();
        },
      });
    } else {
      openConnection();
    }
  };

  const primaryLabel =
    step === 3 && saveDraftMutation.isPending
      ? "Saving draft…"
      : step === STEPS.length - 1
        ? admissionConfirmMutation.isPending
          ? "Reserving capacity…"
          : activateMutation.isPending
            ? "Activating…"
            : activateImmediately
              ? "Activate connection"
              : "Finish as draft"
        : "Next";

  const primaryLoading =
    (step === 3 && saveDraftMutation.isPending) ||
    (step === STEPS.length - 1 && (admissionConfirmMutation.isPending || activateMutation.isPending));

  return (
    <Page width="medium">
      <PageHeader
        back={{ to: "/connections", label: "Connections" }}
        title="New connection"
      />

      <Stepper steps={STEPS} current={step} onStepClick={setStep} />

      {step === 0 && (
        <SourceStep
          failed={sourcesError && !sources.length ? { error: sourcesError, retry: () => refetchSources() } : undefined}
          sources={sources}
          types={types}
          loading={sourcesLoading}
          selectedId={sourceId}
          onSelect={(id) => {
            setSourceId(id);
            setStreamConfigs([]);
            setTableSearch("");
          }}
        />
      )}
      {step === 1 && (
        <DestinationStep
          failed={destsError && !destinations.length ? { error: destsError, retry: () => refetchDests() } : undefined}
          destinations={destinations}
          types={types}
          loading={destsLoading}
          selectedId={destinationId}
          onSelect={setDestinationId}
        />
      )}
      {step === 2 && (
        <StreamsStep
          choiceRule={choiceRule}
          streams={streamConfigs}
          onChange={setStreamConfigs}
          loading={streamsLoading}
          search={tableSearch}
          onSearch={setTableSearch}
          source={sourceConnector}
          destination={destConnector}
          sourceId={sourceId}
          destinationId={destinationId}
          runBy={stepsRunBy(getDestType(selectedDest), destConnector)}
          found={{ shown: availableStreams.length, total: availableStreamsPage?.total ?? 0 }}
        />
      )}
      {step === 3 && (
        <ConfigStep
          config={config}
          onChange={setConfig}
          copy={copy}
          onCopy={setCopy}
          notPossible={notPossible}
          sourceType={getSourceType(selectedSource)}
          toIceberg={isIcebergDestination}
          loadsItself={!!sourceConnector || !!destConnector || captured}
          byCapture={captured}
          writesItself={!!destConnector}
          error={saveDraftMutation.error}
        />
      )}
      {step === 4 && (
        <AdmissionStep
          modes={admissionModes}
          loading={admissionLoading}
          error={admissionError}
          selectedMode={selectedMode}
          onSelect={setSelectedMode}
          byCapture={captured}
        />
      )}
      {step === 5 && (
        <ReviewStep
          name={config.name}
          source={selectedSource}
          destination={selectedDest}
          streams={selectedStreams}
          copy={copy}
          sourceConnector={sourceConnector}
          destConnector={destConnector}
          mode={admissionModes.find((m) => m.mode === selectedMode)}
          activateNow={activateImmediately}
          onActivateNow={setActivateImmediately}
          activationError={activateMutation.error}
          capacityLost={
            admissionConfirmMutation.data?.reserved === false
              ? (admissionConfirmMutation.data.reason ?? "not enough capacity")
              : undefined
          }
        />
      )}

      {blockedReason && (
        <p id="wizard-blocked" className="text-ui text-muted-foreground" aria-live="polite">
          {blockedReason}
        </p>
      )}

      <WizardFooter
        start={
          <>
            <Button
              type="button"
              variant="outline"
              onClick={() => (step > 0 ? setStep(step - 1) : navigate("/connections"))}
            >
              {step === 0 ? "Cancel" : "Back"}
            </Button>
            {step > 0 && (
              <Button
                type="button"
                variant="ghost"
                className="hidden md:inline-flex"
                onClick={() => navigate("/connections")}
              >
                Cancel
              </Button>
            )}
          </>
        }
        meta={`Step ${step + 1} of ${STEPS.length} — ${STEPS[step]?.label}`}
      >
        <Button
          type="button"
          onClick={handlePrimary}
          loading={primaryLoading}
          disabled={!!blockedReason}
          aria-describedby={blockedReason ? "wizard-blocked" : undefined}
        >
          {primaryLabel}
        </Button>
      </WizardFooter>
      {leaveDialog}
    </Page>
  );
}
