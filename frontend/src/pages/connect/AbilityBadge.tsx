import { Badge } from "@/components/ui/badge";
import { abilityOf, type Connector } from "./api";

/** Whether a source sees deletes, or whether a person can be erased at a destination. */
export function AbilityBadge({ connector }: { connector?: Connector }) {
  if (!connector) return null;
  const able = connector.category === "source" ? connector.live_changes : connector.erases_people;
  return <Badge variant={able ? "success" : "warning"}>{abilityOf(connector)}</Badge>;
}
