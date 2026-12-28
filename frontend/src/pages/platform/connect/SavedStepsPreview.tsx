import { useState } from "react";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { StepPreview } from "./StepPreview";

interface Stream {
  stream_id: string;
  stream_name?: string | null;
  source_table_name?: string | null;
  transform_overrides?: { transforms?: unknown[] } | null;
}

const nameOf = (s: Stream) => s.source_table_name ?? s.stream_name ?? "table";

/** For the connection page: the saved steps of one table. */
export function SavedStepsPreview({ connectionId, streams, toPostgres }: { connectionId: string; streams: Stream[]; toPostgres?: boolean }) {
  const withSteps = streams.filter((s) => s.transform_overrides?.transforms?.length);
  const [chosen, setChosen] = useState("");
  const stream = withSteps.find((s) => s.stream_id === chosen) ?? withSteps[0];
  if (!stream) return null;
  return (
    <StepPreview
      question={() => ({ connection_id: connectionId, stream_id: stream.stream_id })}
      table={nameOf(stream)}
      subject={stream.stream_id}
      toPostgres={toPostgres}
    >
      {withSteps.length > 1 && (
        <Select value={stream.stream_id} onValueChange={setChosen}>
          <SelectTrigger className="h-9 w-64" aria-label="Table">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            {withSteps.map((s) => (
              <SelectItem key={s.stream_id} value={s.stream_id}>{nameOf(s)}</SelectItem>
            ))}
          </SelectContent>
        </Select>
      )}
    </StepPreview>
  );
}
