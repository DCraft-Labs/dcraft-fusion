import type { MongoMember } from "./EngineOptions";

export interface MongoValues {
  auth_source: string;
  replica_set: string;
  read_preference: string;
  sample_size: string;
  extra_uri_params: string;
  members: MongoMember[];
}

export const NO_MONGO: MongoValues = {
  auth_source: "admin",
  replica_set: "",
  read_preference: "",
  sample_size: "500",
  extra_uri_params: "",
  members: [],
};

/** From the stored config of a source. */
export function mongoValues(config: Record<string, unknown>): MongoValues {
  const text = (...keys: string[]) => String(keys.map((k) => config[k]).find((v) => v !== undefined && v !== null && v !== "") ?? "");
  return {
    auth_source: text("auth_source", "authSource") || "admin",
    replica_set: text("replica_set", "replicaSet"),
    read_preference: text("read_preference", "readPreference").replace(/^primary$/, ""),
    sample_size: text("sample_size") || "500",
    extra_uri_params: text("extra_uri_params"),
    members: text("extra_hosts")
      .split(",")
      .filter((m) => m.trim())
      .map((m) => {
        const [, host, port] = /^(.*?)(?::(\d+))?$/.exec(m.trim())!;
        return { host, port: port ?? "27017" };
      }),
  };
}

/** For the API. A blank value is undefined. */
export const mongoConfig = (v: MongoValues) => ({
  auth_source: v.auth_source.trim() || "admin",
  replica_set: v.replica_set.trim() || undefined,
  read_preference: v.read_preference || undefined,
  extra_hosts:
    v.members
      .filter((m) => m.host.trim())
      .map((m) => `${m.host.trim()}:${m.port || "27017"}`)
      .join(",") || undefined,
  extra_uri_params: v.extra_uri_params.trim() || undefined,
  sample_size: parseInt(v.sample_size) || 500,
});
