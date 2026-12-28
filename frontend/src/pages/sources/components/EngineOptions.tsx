import { Plus, X } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Section } from "@/components/ui/section";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { FieldGrid, FormField } from "@/pages/connectors/components/FormField";
import { isMysqlType, isPostgresType } from "@/pages/connectors/components/connector-meta";

export interface EngineValues {
  publication: string;
  server_id: string;
  auth_source: string;
  replica_set: string;
  read_preference: string;
  sample_size: string;
  extra_uri_params: string;
}

export interface MongoMember {
  host: string;
  port: string;
}

interface EngineOptionsProps {
  type: string;
  value: EngineValues;
  onChange: (patch: Partial<EngineValues>) => void;
  members: MongoMember[];
  onMembers: (members: MongoMember[]) => void;
}

/** The settings that only one kind of database has. */
export function EngineOptions({ type, value, onChange, members, onMembers }: EngineOptionsProps) {
  const isPg = isPostgresType(type);
  const isMysql = isMysqlType(type);
  const isMongo = type === "mongodb";
  const setField = (field: keyof EngineValues, next: string) => onChange({ [field]: next });

  return (
    <>
      {isPg && (
        <Section variant="panel" title="PostgreSQL">
          <FormField
            label="Publication"
            optional
            hint="Only the tables of this publication are listed when the source is searched. Capture makes its own publication and replication slot."
          >
            {({ id, ...a11y }) => (
              <Input id={id} {...a11y} className="font-mono sm:max-w-xs" value={value.publication} onChange={(e) => setField("publication", e.target.value)} />
            )}
          </FormField>
        </Section>
      )}

      {isMysql && (
        <Section variant="panel" title="MySQL capture">
          <FormField
            label="Replication server ID"
            hint="Unique replica ID presented to the MySQL binlog (1 to 4,294,967,295). A random value is pre-filled."
          >
            {({ id, ...a11y }) => (
              <Input id={id} {...a11y} type="number" min={1} max={4294967295} value={value.server_id} onChange={(e) => setField("server_id", e.target.value)} className="sm:max-w-xs" />
            )}
          </FormField>
        </Section>
      )}

      {isMongo && (
        <Section variant="panel" title="MongoDB options">
          <div className="space-y-4">
            <FieldGrid>
              <FormField label="Auth source" hint='Database where the user is defined (usually "admin").'>
                {({ id, ...a11y }) => (
                  <Input id={id} {...a11y} className="font-mono" value={value.auth_source} onChange={(e) => setField("auth_source", e.target.value)} placeholder="admin" />
                )}
              </FormField>
              <FormField label="Replica set name" optional hint="Capture then reads only from members of this set.">
                {({ id, ...a11y }) => (
                  <Input id={id} {...a11y} className="font-mono" value={value.replica_set} onChange={(e) => setField("replica_set", e.target.value)} placeholder="rs0" />
                )}
              </FormField>
            </FieldGrid>
            <FieldGrid>
              <FormField label="Read preference" hint="Which members the first load and the log are read from. The current state of an updated document always comes from the primary.">
                {({ id, ...a11y }) => (
                  <Select value={value.read_preference || "__default__"} onValueChange={(v) => setField("read_preference", v === "__default__" ? "" : v)}>
                    <SelectTrigger id={id} {...a11y}>
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value="__default__">primary (default)</SelectItem>
                      <SelectItem value="primaryPreferred">primaryPreferred</SelectItem>
                      <SelectItem value="secondary">secondary</SelectItem>
                      <SelectItem value="secondaryPreferred">secondaryPreferred</SelectItem>
                      <SelectItem value="nearest">nearest</SelectItem>
                    </SelectContent>
                  </Select>
                )}
              </FormField>
              <FormField label="Schema sample size" hint="Only for the table search: documents looked at per collection (50 to 10,000).">
                {({ id, ...a11y }) => (
                  <Input id={id} {...a11y} type="number" min={50} max={10000} value={value.sample_size} onChange={(e) => setField("sample_size", e.target.value)} placeholder="500" />
                )}
              </FormField>
            </FieldGrid>

            <div className="space-y-2">
              <p className="text-ui font-medium text-foreground">Additional replica set members</p>
              <p className="text-xs text-muted-foreground">If the host above does not answer, capture finds the set through these. They cannot be used with an SSH tunnel.</p>
              {members.map((h, i) => (
                <div key={i} className="flex items-center gap-2">
                  <Input
                    className="flex-1 font-mono"
                    aria-label={`Member ${i + 1} host`}
                    value={h.host}
                    onChange={(e) => {
                      const updated = [...members];
                      updated[i] = { ...updated[i], host: e.target.value };
                      onMembers(updated);
                    }}
                    placeholder="10.1.2.3"
                  />
                  <Input
                    className="w-24"
                    inputMode="numeric"
                    aria-label={`Member ${i + 1} port`}
                    value={h.port}
                    onChange={(e) => {
                      const updated = [...members];
                      updated[i] = { ...updated[i], port: e.target.value };
                      onMembers(updated);
                    }}
                    placeholder="27017"
                  />
                  <Button type="button" size="icon-sm" variant="ghost" aria-label={`Remove member ${i + 1}`} onClick={() => onMembers(members.filter((_, j) => j !== i))}>
                    <X />
                  </Button>
                </div>
              ))}
              <Button type="button" size="sm" variant="outline" onClick={() => onMembers([...members, { host: "", port: "27017" }])}>
                <Plus />
                Add member
              </Button>
            </div>

            <FormField label="Additional URI parameters" optional hint="As name=value with & between them. Parameters that capture cannot use are refused when you save.">
              {({ id, ...a11y }) => (
                <Input
                  id={id}
                  {...a11y}
                  className="font-mono"
                  value={value.extra_uri_params}
                  onChange={(e) => setField("extra_uri_params", e.target.value)}
                  placeholder="connectTimeoutMS=10000&appName=dcraft"
                />
              )}
            </FormField>
          </div>
        </Section>
      )}
    </>
  );
}
