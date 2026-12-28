import { extractTransformSteps, TRANSFORM_LABEL, type TransformType } from "../components/transform-steps";
import type { TransformRow } from "./ConfigTabs";
import type { StreamRecord } from "@/lib/records";

/** One row per configured transform step across the connection's streams. */
export function transformRows(detailedStreams: StreamRecord[]): TransformRow[] {
    const rows: TransformRow[] = [];
    for (const s of detailedStreams) {
      const sName = s.source_schema_name
        ? `${s.source_schema_name}.${s.source_table_name ?? s.stream_name}`
        : (s.source_table_name ?? s.stream_name ?? "stream");
      const steps = extractTransformSteps(s.transform_overrides);
      steps.forEach((step, idx) => {
        const detail =
          step.expression ||
          step.op ||
          step.strategy ||
          step.to_type ||
          step.function ||
          step.json_path ||
          step.child_table ||
          "—";
        rows.push({
          key: `${s.stream_id}-${step.id ?? idx}`,
          streamName: sName,
          column: step.column ?? "—",
          type: TRANSFORM_LABEL[step.type as TransformType] ?? step.type ?? "Transform",
          outputColumn: step.output_column ?? step.column ?? "—",
          detail: String(detail),
          raw: step,
        });
      });
    }
    return rows;
}
