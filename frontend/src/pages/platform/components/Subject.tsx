import { CopyableId } from "@/components/ui/copyable-id";
import { useIsAdministrator, usePeople } from "@/pages/settings/people/api";
import { useAgents, useMyId } from "../api";

/** Names "user:<id>", "agent:<subject>", "role:<name>" or "service:<name>". Only administrators
 * may read the list of people, so everybody else sees an ID. */
export function Subject({ value }: { value: string | null | undefined }) {
  const me = useMyId();
  const agents = useAgents();
  const people = usePeople(useIsAdministrator());
  if (!value) return <span className="text-faint">Not known</span>;
  if (value === "*") return <>Everyone</>;
  const at = value.indexOf(":");
  const kind = value.slice(0, at);
  const id = value.slice(at + 1);
  const person = kind === "user" ? people.data?.find((p) => p.user_id === id) : undefined;
  if (person && id !== me) return <span title={person.email}>{person.name || person.username}</span>;
  if (kind === "user") return id === me ? <>You</> : <>User <CopyableId value={id} label="user ID" /></>;
  if (kind === "agent") {
    const name = agents.data?.find((a) => a.external_subject === id)?.name;
    return <span title={id}>Agent {name ?? id}</span>;
  }
  if (kind === "role") return <>Role {id}</>;
  if (kind === "service") return <>Service {id}</>;
  return <span className="break-all">{value}</span>;
}
