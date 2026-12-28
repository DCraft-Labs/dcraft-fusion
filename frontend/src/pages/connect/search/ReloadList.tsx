import { Link } from "react-router-dom";
import type { Reloaded } from "./api";

/** Connections that are loaded again. Some the platform cannot start by itself. */
export function ReloadList({ connections }: { connections: Reloaded[] }) {
  if (connections.length === 0) return <p className="mt-2">No running connection writes into this store.</p>;
  return (
    <ul className="mt-2 list-inside list-disc">
      {connections.map((c) => (
        <li key={c.id}>
          <Link to={`/connections/${c.id}`} className="font-medium hover:underline">{c.name}</Link>
          {c.by_hand && ": this source cannot be asked for a new load from here. Start it on the page of the connection."}
        </li>
      ))}
    </ul>
  );
}
