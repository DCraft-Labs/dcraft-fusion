import { useMutation, useQuery } from "@tanstack/react-query";
import { Button } from "@/components/ui/button";
import { InlineAlert } from "@/components/ui/inline-alert";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";

interface HostKey {
  host_key: string;
  fingerprint: string;
}

interface HostKeyProps {
  host: string;
  port: string;
  /** The confirmed key, empty when nobody confirmed one yet. */
  value: string;
  onConfirm: (key: string) => void;
}

/** The key of an SSH server: read from the server, and used only after a person has compared it. */
export function HostKeyField({ host, port, value, onConfirm }: HostKeyProps) {
  const read = useMutation({
    mutationFn: (of: { host: string; port: number }) => api.post<HostKey>("/capture/ssh-host-key", of).then((r) => r.data),
  });
  const address = { host: host.trim(), port: parseInt(port) || 22 };
  // An answer for a server that is no longer in the form says nothing about this one.
  const current = read.variables?.host === address.host && read.variables.port === address.port;
  const seen = current ? read.data : undefined;
  const confirmed = !!value && (!seen || seen.host_key === value);
  const stored = useQuery({ queryKey: ["ssh-fingerprint", value], queryFn: () => fingerprint(value), enabled: !!value, staleTime: Infinity, retry: false });

  return (
    <div className="space-y-2">
      {confirmed && (
        <InlineAlert tone="success" title="The key of this server is confirmed">
          <span className="break-all font-mono text-xs">{stored.data ?? value}</span>
        </InlineAlert>
      )}
      {seen && !confirmed && (
        <InlineAlert tone={value ? "error" : "warning"} title={value ? "The server shows another key than the confirmed one" : "Is this your SSH server?"}>
          <div className="space-y-2">
            <p className="break-all font-mono text-xs text-foreground">{seen.fingerprint}</p>
            <p>
              Compare this with the fingerprint that the administrator of the server gives you. On the server it is shown by{" "}
              <code className="break-all">ssh-keygen -lf /etc/ssh/ssh_host_{keyName(seen.host_key)}_key.pub</code>
              {value ? ". If the server was not set up again, somebody may be posing as it." : "."}
            </p>
            <Button type="button" size="sm" variant="outline" onClick={() => onConfirm(seen.host_key)}>
              It is the same, use this key
            </Button>
          </div>
        </InlineAlert>
      )}
      {current && read.isError && (
        <InlineAlert tone="error" title="The key could not be read">
          {formatApiDetail(read.error)}
        </InlineAlert>
      )}
      <Button type="button" size="sm" variant="outline" disabled={!address.host} loading={read.isPending} onClick={() => read.mutate(address)}>
        {value || seen ? "Read the key again" : "Read the key of the server"}
      </Button>
    </div>
  );
}

/** As ssh-keygen shows it. Browsers calculate it only on https and on this computer; elsewhere the key itself is shown. */
async function fingerprint(line: string): Promise<string> {
  const key = Uint8Array.from(atob(line.trim().split(/\s+/)[1]), (c) => c.charCodeAt(0));
  const hash = new Uint8Array(await crypto.subtle.digest("SHA-256", key));
  return "SHA256:" + btoa(String.fromCharCode(...hash)).replace(/=+$/, "");
}

const keyName = (line: string) => (line.startsWith("ssh-ed25519") ? "ed25519" : line.startsWith("ssh-rsa") ? "rsa" : "ecdsa");
