import { ModuleScreen } from "../components/ModuleScreen";
import { PRIVACY_TEXT } from "../privacy/api";
import { Comparisons } from "./Comparisons";

/** Belongs to the module Privacy. */
export function ComparisonsPage() {
  return (
    <ModuleScreen {...PRIVACY_TEXT} title="Comparisons" whenOn="Comparisons belong to the Privacy module. Switch it on to check whether a copy holds the same rows as its source. It changes no data by itself.">
      <Comparisons />
    </ModuleScreen>
  );
}
