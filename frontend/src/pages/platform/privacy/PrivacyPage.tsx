import { useState } from "react";
import { Settings2, Upload, UserX } from "lucide-react";
import { useSearchParams } from "react-router-dom";
import { loadFailed } from "@/lib/query-client";
import { Button } from "@/components/ui/button";
import { StaleNotice } from "@/components/ui/error-state";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { useCan } from "../api";
import { Answer, type AnswerText } from "../components/Answer";
import { ModuleScreen } from "../components/ModuleScreen";
import { count } from "../labels";
import { AgainTab } from "./AgainTab";
import { ErasuresTable } from "./ErasuresTable";
import { HoldsTable } from "./HoldsTable";
import { IntakesTab } from "./IntakesTab";
import { KeptOutTable } from "./KeptOutTable";
import { KeysTab } from "./KeysTab";
import { PersonTables } from "./PersonTables";
import { PlacesTab } from "./PlacesTab";
import { PrivacySettingsDialog } from "./PrivacySettingsDialog";
import { RequestErasureDialog } from "./RequestErasureDialog";
import { UploadDialog } from "./UploadDialog";
import { PRIVACY_TEXT, tablesIn, useReadiness, type Readiness } from "./api";

function readyAnswer(r: Readiness): AnswerText {
  const unchecked = r.unchecked_columns > 0
    ? `${count(r.unchecked_columns, "column")} ${r.unchecked_columns === 1 ? "was" : "were"} never checked for personal data, so there may be more tables with people in them.`
    : undefined;
  if (!r.person_hash_key_set)
    return { tone: "error", title: "No. The server has no key to recognise an erased person with", body: "Your administrator must set PERSON_HASH_KEY on the server first." };
  if (r.tables === 0) return { tone: "neutral", title: "There are no tables to erase anyone from yet" };
  const missed = tablesIn(r.not_covered);
  if (missed === r.tables)
    return { tone: "error", title: "No. No table is covered yet", body: "Set the person key of each table that holds people, under Tables." };
  if (r.not_covered.length > 0)
    return { tone: "warning", title: `Only from some tables. ${missed} of ${r.tables} are not fully covered`, body: "An erasure leaves those as they are. See why under Tables." };
  if (r.unguarded_connections.length > 0)
    return { tone: "warning", title: "Yes, but an erasure would have to wait", body: `${count(r.unguarded_connections.length, "active connection")} did not confirm that ${r.unguarded_connections.length === 1 ? "it keeps" : "they keep"} erased people out. Check that their writers run.` };
  if (unchecked) return { tone: "info", title: "Yes, from every table we know to hold people", body: unchecked };
  return { tone: "success", title: `Yes. ${r.tables === 1 ? "The only table is" : `All ${r.tables} tables are`} covered` };
}

const TABS = [
  ["requests", "Requests"],
  ["tables", "Tables"],
  ["holds", "Legal holds"],
  ["kept-out", "Kept out"],
  ["places", "Other places"],
  ["again", "After a restore"],
  ["systems", "Connected systems"],
  ["keys", "Encryption keys"],
] as const;

function PrivacyContent() {
  const readiness = useReadiness();
  const [params, setParams] = useSearchParams();
  const tab = TABS.find(([id]) => id === params.get("tab"))?.[0] ?? "requests";
  return (
    <>
      <StaleNotice queries={[readiness]} />
      {loadFailed(readiness) ? (
        <Answer answer={{ tone: "error", title: "Couldn't tell which tables are covered" }} action={<Button size="sm" variant="outline" onClick={() => readiness.refetch()}>Retry</Button>} />
      ) : (
        <Answer answer={readiness.data && readyAnswer(readiness.data)} />
      )}
      <Tabs value={tab} onValueChange={(t) => setParams(t === "requests" ? {} : { tab: t }, { replace: true })}>
        <TabsList>{TABS.map(([id, label]) => <TabsTrigger key={id} value={id}>{label}</TabsTrigger>)}</TabsList>
        <TabsContent value="requests"><ErasuresTable /></TabsContent>
        <TabsContent value="tables"><PersonTables /></TabsContent>
        <TabsContent value="holds"><HoldsTable /></TabsContent>
        <TabsContent value="kept-out"><KeptOutTable /></TabsContent>
        <TabsContent value="places"><PlacesTab /></TabsContent>
        <TabsContent value="again"><AgainTab /></TabsContent>
        <TabsContent value="systems"><IntakesTab /></TabsContent>
        <TabsContent value="keys"><KeysTab /></TabsContent>
      </Tabs>
    </>
  );
}

export function PrivacyPage() {
  const canRequest = useCan("privacy:request");
  const canWrite = useCan("platform:write");
  const [open, setOpen] = useState<"request" | "upload" | "settings" | null>(null);
  const close = () => setOpen(null);
  return (
    <ModuleScreen
      {...PRIVACY_TEXT}
      actions={canRequest && <Button onClick={() => setOpen("request")}><UserX />Request erasure</Button>}
      secondaryActions={[
        ...(canRequest ? [{ label: "Upload a list", icon: <Upload />, onSelect: () => setOpen("upload") }] : []),
        ...(canWrite ? [{ label: "Settings", icon: <Settings2 />, onSelect: () => setOpen("settings") }] : []),
      ]}
    >
      <PrivacyContent />
      {open === "request" && <RequestErasureDialog onClose={close} />}
      {open === "upload" && <UploadDialog onClose={close} />}
      {open === "settings" && <PrivacySettingsDialog onClose={close} />}
    </ModuleScreen>
  );
}
