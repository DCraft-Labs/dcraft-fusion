import type { ReactNode } from "react";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Skeleton } from "@/components/ui/skeleton";

export interface AnswerText {
  tone: "success" | "warning" | "error" | "info" | "neutral";
  title: ReactNode;
  body?: ReactNode;
}

/** The answer to the screen's question, above everything else. */
export function Answer({ answer, action }: { answer: AnswerText | undefined; action?: ReactNode }) {
  if (!answer) return <Skeleton className="h-16 w-full" />;
  return (
    <div role="status">
      <InlineAlert tone={answer.tone} title={answer.title} action={action}>
        {answer.body}
      </InlineAlert>
    </div>
  );
}
