import { ErrorState } from "@/components/ui/error-state";
import { KeyValue } from "@/components/ui/key-value";
import { Section } from "@/components/ui/section";
import { useWebhookAddress } from "./api";

/** The address that a person enters at the sender of a webhook. */
export function WebhookAddress({ id }: { id: string }) {
  const { data, error, refetch } = useWebhookAddress(id);
  if (error) return <ErrorState size="sm" title="Couldn't load the address" error={error} onRetry={() => refetch()} />;
  if (!data) return null;
  return (
    <Section
      variant="panel"
      title="Address for the sender"
      description="Enter it at the sender, after the public HTTPS name of your webhook port (8184 of the connect service)."
    >
      <KeyValue
        columns={1}
        items={[
          { label: "Address", value: data.path, mono: true, copy: data.path },
          ...(data.old_path
            ? [{ label: "Older address", value: data.old_path, mono: true, copy: data.old_path, hint: "Still works. It ends when you change the name of the endpoint." }]
            : []),
        ]}
      />
    </Section>
  );
}
