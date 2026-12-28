import { Link, useParams } from "react-router-dom";
import { loadFailed } from "@/lib/query-client";
import { DetailLoadError, StaleNotice } from "@/components/ui/error-state";
import { Button } from "@/components/ui/button";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Section } from "@/components/ui/section";
import { Skeleton } from "@/components/ui/skeleton";
import { ChangesSetAside } from "./ChangesSetAside";
import { FailedLoads } from "./FailedLoads";
import { useDlqDetail } from "./api";

export function DLQDetailPage() {
  const { connectionId } = useParams<{ connectionId: string }>();
  const query = useDlqDetail(connectionId);
  const { data } = query;

  if (loadFailed(query)) {
    return (
      <Page>
        <DetailLoadError
          error={query.error}
          what="Connection"
          backTo="/dlq"
          backLabel="Back to the queue"
          onRetry={() => query.refetch()}
        />
      </Page>
    );
  }

  return (
    <Page>
      <PageHeader
        back={{ to: "/dlq", label: "Dead letter queue" }}
        title={data?.connection_name ?? "Dead letters"}
        actions={
          <Button asChild variant="outline" size="sm">
            <Link to={`/connections/${connectionId}`}>Open connection</Link>
          </Button>
        }
      />
      <StaleNotice queries={[query]} />
      {!data ? (
        <Skeleton className="h-64 w-full" />
      ) : (
        <>
          <Section
            title="Changes set aside"
            description={`The ${data.writer} could not write these. Fix the cause first, then send them again. Rows that changed again since are left out.`}
          >
            <ChangesSetAside detail={data} />
          </Section>
          <Section title="Failed parts of a first load" description="These ran out of retries. Their rows are missing at the destination.">
            <FailedLoads detail={data} />
          </Section>
        </>
      )}
    </Page>
  );
}
