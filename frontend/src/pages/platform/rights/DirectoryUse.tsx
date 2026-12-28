import { useState } from "react";
import { loadFailed } from "@/lib/query-client";
import { formatApiDetail } from "@/lib/api-errors";
import { formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { ErrorState } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { KeyValue } from "@/components/ui/key-value";
import { Label } from "@/components/ui/label";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { Switch } from "@/components/ui/switch";
import { useCan } from "../api";
import { duration, useDirectory, useDirectorySwitch, useWho } from "./api";

/** Okta and Microsoft Entra: whether their groups decide what people find. */
export function DirectoryUse({ id }: { id: string }) {
  const query = useDirectory(id);
  const change = useDirectorySwitch(id);
  const mayChange = useCan("platform:write"); // groups decide who sees what
  const mayAsk = useCan("sources:update");
  const d = query.data;
  if (loadFailed(query)) {
    return <ErrorState size="sm" title="Couldn't load the directory" error={query.error} onRetry={() => query.refetch()} />;
  }
  if (!d) return null;

  return (
    <Section
      variant="panel"
      title="Use its groups for access rules"
      description="AI search then takes a person's groups from here instead of from the sign-in token, where an old group stays until the token ends. Needs no connection. Only people who may change rules can switch it."
      actions={
        <Switch aria-label="Use its groups for access rules" checked={d.used} disabled={!mayChange || change.isPending} onCheckedChange={(on) => change.mutate(on)} />
      }
    >
      {!d.used ? (
        <p className="text-ui text-muted-foreground">Off. The groups in a person's sign-in token count, unless another directory is used.</p>
      ) : (
        <div className="space-y-4">
          {d.error && (
            <InlineAlert tone={d.usable ? "warning" : "error"} title="The directory cannot be read">
              <p className="break-words">{d.error}</p>
            </InlineAlert>
          )}
          {!d.usable && (
            <InlineAlert tone="warning" title={d.as_of ? "Its groups count for nobody now" : "Waiting for the first reading"}>
              {d.as_of
                ? `The last reading is older than ${duration(d.stale_after_seconds)}. People see less than they should until it can be read again.`
                : "Until then nobody is in any of its groups."}
            </InlineAlert>
          )}
          <KeyValue
            columns={3}
            items={[
              { label: "People who may sign in", value: formatNumber(d.people) },
              {
                label: "Groups",
                value: formatNumber(d.groups),
                hint: d.groups_hidden > 0 ? `${formatNumber(d.groups_hidden)} keep their members hidden, so they give nobody anything.` : undefined,
              },
              {
                label: "A change arrives after",
                value: d.worst_seconds == null ? null : `${duration(d.worst_seconds)} at most in the last hour`,
                hint: d.as_of && <>Complete up to <RelativeTime date={d.as_of} refreshMs={5000} />.</>,
              },
            ]}
          />
          <p className="max-w-[80ch] text-ui text-muted-foreground">
            A person is found by the mail address in the sign-in token, and only when the token says that it is verified (email_verified). Tokens that
            come straight from Microsoft Entra usually lack that. Your sign-in service must add it, or nobody gets a group from here. Entra groups
            are named by their ID in rules.
          </p>
          {mayAsk && <Who id={id} />}
        </div>
      )}
    </Section>
  );
}

function Who({ id }: { id: string }) {
  const [email, setEmail] = useState("");
  const who = useWho(id);
  return (
    <form
      className="space-y-2"
      onSubmit={(e) => {
        e.preventDefault();
        if (email.trim()) who.mutate(email.trim());
      }}
    >
      <Label htmlFor="directory-who">See the groups of a person</Label>
      <div className="flex max-w-lg gap-2">
        <Input
          id="directory-who"
          type="email"
          placeholder="name@example.com"
          value={email}
          onChange={(e) => {
            setEmail(e.target.value);
            who.reset();
          }}
        />
        <Button type="submit" variant="outline" loading={who.isPending} disabled={email.trim().length < 3}>
          Look up
        </Button>
      </div>
      {who.isError && <p className="text-ui text-destructive">{formatApiDetail(who.error)}</p>}
      {who.data && !who.data.known && (
        <p className="text-ui text-muted-foreground">
          This directory does not know the address, the person may not sign in, or two accounts share it. No group counts.
        </p>
      )}
      {who.data?.known && (
        <p className="break-words text-ui">{who.data.groups.length ? <span className="font-mono">{who.data.groups.join(", ")}</span> : "In no group."}</p>
      )}
    </form>
  );
}
