import type { ReactNode } from "react";
import { useQuery } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { Input } from "@/components/ui/input";
import { Textarea } from "@/components/ui/textarea";
import { Switch } from "@/components/ui/switch";
import { Label } from "@/components/ui/label";
import { Button } from "@/components/ui/button";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Select, SelectTrigger, SelectValue, SelectContent, SelectItem } from "@/components/ui/select";
import { Disclosure } from "./Disclosure";
import { HostKeyField } from "./HostKeyField";
import { FieldGrid, FormField } from "./FormField";

export type SslMode = "disable" | "allow" | "prefer" | "require" | "verify-ca" | "verify-full";

export interface TlsValues {
  ssl_enabled: boolean;
  ssl_mode?: SslMode;
  ssl_ca?: string;
  ssl_cert?: string;
  ssl_key?: string;
}

export interface SshValues {
  ssh_enabled: boolean;
  tunnel_host: string;
  tunnel_port: string;
  tunnel_username: string;
  tunnel_auth_method: string;
  tunnel_password: string;
  tunnel_private_key: string;
  tunnel_passphrase?: string;
  /** Sources only: the confirmed key of the server. */
  tunnel_host_key?: string;
}

const SSL_MODES: Array<[SslMode, string, string]> = [
  ["disable", "disable", "No TLS"],
  ["allow", "allow", "Plain first, fall back to TLS"],
  ["prefer", "prefer", "TLS first, fall back to plain"],
  ["require", "require", "TLS required, certificate not verified"],
  ["verify-ca", "verify-ca", "Verify the server certificate against the CA"],
  ["verify-full", "verify-full", "Verify certificate and host name"],
];

const PEM_CERT = "-----BEGIN CERTIFICATE-----\n...\n-----END CERTIFICATE-----";
const PEM_KEY = "-----BEGIN RSA PRIVATE KEY-----\n...\n-----END RSA PRIVATE KEY-----";

function ToggleRow({ id, label, hint, checked, disabled, onChange }: { id: string; label: string; hint?: ReactNode; checked: boolean; disabled?: boolean; onChange: (v: boolean) => void }) {
  return (
    <div className="flex items-start justify-between gap-4">
      <div className="min-w-0">
        <Label htmlFor={id}>{label}</Label>
        {hint && <p className="mt-0.5 text-xs text-muted-foreground">{hint}</p>}
      </div>
      <Switch id={id} checked={checked} disabled={disabled} onCheckedChange={onChange} />
    </div>
  );
}

interface SslProps<T extends TlsValues> {
  value: T;
  onChange: (patch: Partial<TlsValues>) => void;
  idPrefix: string;
  /** Edit pages of some connectors only toggle TLS and keep the stored certificates. */
  showCerts?: boolean;
  showMode?: boolean;
  defaultOpen?: boolean;
}

export function SslFields<T extends TlsValues>({ value, onChange, idPrefix, showCerts = true, showMode = true, defaultOpen }: SslProps<T>) {
  const needsCa = value.ssl_mode === "verify-ca" || value.ssl_mode === "verify-full";
  const summary = value.ssl_enabled ? (showMode ? (value.ssl_mode ?? "on") : "On") : "Off";
  return (
    <Disclosure title="SSL / TLS" summary={summary} defaultOpen={defaultOpen}>
      <ToggleRow
        id={`${idPrefix}-ssl`}
        label="Encrypt the connection with TLS"
        checked={value.ssl_enabled}
        onChange={(v) => onChange({ ssl_enabled: v })}
      />
      {value.ssl_enabled && showMode && (
        <FormField label="SSL mode" hint={SSL_MODES.find(([m]) => m === value.ssl_mode)?.[2]}>
          {({ id }) => (
            <Select value={value.ssl_mode ?? "require"} onValueChange={(v) => onChange({ ssl_mode: v as SslMode })}>
              <SelectTrigger id={id}>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {SSL_MODES.map(([m, label]) => (
                  <SelectItem key={m} value={m}>
                    {label}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          )}
        </FormField>
      )}
      {value.ssl_enabled && showCerts && (
        <>
          {(needsCa || !showMode) && (
            <FormField label="CA certificate (PEM)" optional={!needsCa}>
              {({ id }) => (
                <Textarea id={id} className="min-h-20 font-mono text-xs" value={value.ssl_ca ?? ""} onChange={(e) => onChange({ ssl_ca: e.target.value })} placeholder={PEM_CERT} />
              )}
            </FormField>
          )}
          <FormField label="Client certificate (PEM)" optional>
            {({ id }) => (
              <Textarea id={id} className="min-h-20 font-mono text-xs" value={value.ssl_cert ?? ""} onChange={(e) => onChange({ ssl_cert: e.target.value })} placeholder={PEM_CERT} />
            )}
          </FormField>
          <FormField label="Client private key (PEM)" optional>
            {({ id }) => (
              <Textarea id={id} className="min-h-20 font-mono text-xs" value={value.ssl_key ?? ""} onChange={(e) => onChange({ ssl_key: e.target.value })} placeholder={PEM_KEY} />
            )}
          </FormField>
        </>
      )}
    </Disclosure>
  );
}

interface TunnelTest {
  onTest: () => void;
  pending: boolean;
  result: { status?: string; message?: string | null } | null;
}

interface SshProps<T extends SshValues> {
  value: T;
  onChange: (patch: Partial<SshValues>) => void;
  idPrefix: string;
  /** Edit forms leave secrets blank to keep what is stored. */
  keepSecretsHint?: boolean;
  tunnelTest?: TunnelTest;
  /** The type of a source. Its capture uses the tunnel; the writers of a destination do not. */
  sourceType?: string;
  defaultOpen?: boolean;
}

export function SshTunnelFields<T extends SshValues>({ value, onChange, idPrefix, keepSecretsHint, tunnelTest, sourceType, defaultOpen }: SshProps<T>) {
  const { data: tunnel } = useQuery({
    queryKey: ["capture", "ssh-tunnel", sourceType],
    queryFn: () => api.get<{ possible: boolean; reason: string }>("/capture/ssh-tunnel", { params: { connector_type: sourceType } }).then((r) => r.data),
    enabled: !!sourceType,
  });
  const refused = tunnel && !tunnel.possible ? tunnel.reason : null;
  const keyAuth = value.tunnel_auth_method === "key";
  const keepHint = keepSecretsHint ? "Leave blank to keep the stored value." : undefined;
  // Another server has another key.
  const forget = sourceType ? { tunnel_host_key: "" } : {};
  const success = tunnelTest?.result?.status === "success";
  return (
    <Disclosure title="SSH tunnel" summary={value.ssh_enabled ? (value.tunnel_host || "On") : "Off"} defaultOpen={defaultOpen}>
      <ToggleRow
        id={`${idPrefix}-ssh`}
        label="Connect through an SSH bastion"
        hint={refused ?? "The database connection is made through the bastion. TLS is configured separately."}
        checked={value.ssh_enabled}
        disabled={!!refused && !value.ssh_enabled}
        onChange={(v) => onChange({ ssh_enabled: v })}
      />
      {value.ssh_enabled && (
        <>
          {refused && (
            <InlineAlert tone="error" title="This source cannot be read through a tunnel">
              {refused}
            </InlineAlert>
          )}
          <div className="grid grid-cols-1 gap-4 sm:grid-cols-[minmax(0,1fr)_7rem]">
            <FormField label="Bastion host" required>
              {({ id }) => <Input id={id} value={value.tunnel_host} onChange={(e) => onChange({ tunnel_host: e.target.value, ...forget })} placeholder="bastion.example.com" />}
            </FormField>
            <FormField label="Port">
              {({ id }) => <Input id={id} inputMode="numeric" value={value.tunnel_port} onChange={(e) => onChange({ tunnel_port: e.target.value, ...forget })} placeholder="22" />}
            </FormField>
          </div>
          <FieldGrid>
            <FormField label="SSH username" required>
              {({ id }) => <Input id={id} value={value.tunnel_username} onChange={(e) => onChange({ tunnel_username: e.target.value })} placeholder="ubuntu" />}
            </FormField>
            <FormField label="Authentication">
              {({ id }) => (
                <Select value={value.tunnel_auth_method} onValueChange={(v) => onChange({ tunnel_auth_method: v })}>
                  <SelectTrigger id={id}>
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="password">Password</SelectItem>
                    <SelectItem value="key">Private key</SelectItem>
                  </SelectContent>
                </Select>
              )}
            </FormField>
          </FieldGrid>
          {keyAuth ? (
            <>
              <FormField label="Private key (PEM)" required={!keepSecretsHint} hint={keepHint}>
                {({ id, ...a11y }) => (
                  <Textarea id={id} {...a11y} className="min-h-24 font-mono text-xs" value={value.tunnel_private_key} onChange={(e) => onChange({ tunnel_private_key: e.target.value })} placeholder={PEM_KEY} />
                )}
              </FormField>
              <FormField label="Passphrase" optional>
                {({ id }) => <Input id={id} type="password" autoComplete="off" value={value.tunnel_passphrase ?? ""} onChange={(e) => onChange({ tunnel_passphrase: e.target.value })} />}
              </FormField>
            </>
          ) : (
            <FormField label="SSH password" required={!keepSecretsHint} hint={keepHint}>
              {({ id, ...a11y }) => <Input id={id} {...a11y} type="password" autoComplete="new-password" value={value.tunnel_password} onChange={(e) => onChange({ tunnel_password: e.target.value })} />}
            </FormField>
          )}
          {sourceType && (
            <div className="space-y-1.5">
              <p className="text-ui font-medium text-foreground">Key of the SSH server</p>
              <HostKeyField host={value.tunnel_host} port={value.tunnel_port} value={value.tunnel_host_key ?? ""} onConfirm={(key) => onChange({ tunnel_host_key: key })} />
            </div>
          )}
          {tunnelTest && value.tunnel_host && (
            <div className="space-y-2">
              <Button type="button" size="sm" variant="outline" loading={tunnelTest.pending} onClick={tunnelTest.onTest}>
                Test SSH tunnel
              </Button>
              {tunnelTest.result && (
                <InlineAlert tone={success ? "success" : "error"} title={success ? "Tunnel is up" : "Tunnel failed"}>
                  {tunnelTest.result.message}
                </InlineAlert>
              )}
            </div>
          )}
        </>
      )}
    </Disclosure>
  );
}
