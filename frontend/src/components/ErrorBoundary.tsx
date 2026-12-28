import React from "react";
import { Link, useLocation } from "react-router-dom";
import { CircleAlert, RotateCcw } from "lucide-react";
import { Button } from "@/components/ui/button";

interface Props {
  children: React.ReactNode;
}

interface State {
  hasError: boolean;
  error: Error | null;
}

class ErrorBoundaryInner extends React.Component<Props & { locationKey: string }, State> {
  constructor(props: Props & { locationKey: string }) {
    super(props);
    this.state = { hasError: false, error: null };
  }

  static getDerivedStateFromError(error: Error): State {
    return { hasError: true, error };
  }

  componentDidUpdate(prevProps: Props & { locationKey: string }) {
    // Reset when the route changes (back/forward navigation).
    if (prevProps.locationKey !== this.props.locationKey && this.state.hasError) {
      this.setState({ hasError: false, error: null });
    }
  }

  render() {
    if (this.state.hasError) {
      const message = this.state.error?.message;
      return (
        <div role="alert" className="mx-auto flex max-w-xl flex-col items-start gap-5 py-12 sm:py-20">
          <span className="flex size-10 items-center justify-center rounded-lg border border-[var(--status-failed-line)] bg-[var(--status-failed-soft)] text-[var(--status-failed)]">
            <CircleAlert className="size-5" aria-hidden="true" />
          </span>
          <div className="space-y-1.5">
            <h1 className="text-lg font-semibold text-foreground">This page hit an error</h1>
            <p className="text-sm text-muted-foreground">
              Something in this view failed to render. Your pipelines are not affected. Try again, or go back to
              Connections.
            </p>
          </div>
          {message && (
            <pre className="max-h-40 w-full overflow-auto rounded-lg border border-border bg-surface-1 p-3 font-mono text-xs leading-5 text-muted-foreground whitespace-pre-wrap [overflow-wrap:anywhere]">
              {message}
            </pre>
          )}
          <div className="flex flex-wrap gap-2">
            <Button onClick={() => this.setState({ hasError: false, error: null })}>
              <RotateCcw />
              Try again
            </Button>
            <Button variant="outline" asChild>
              <Link to="/connections">Go to Connections</Link>
            </Button>
          </div>
        </div>
      );
    }
    return this.props.children;
  }
}

export function ErrorBoundary({ children }: Props) {
  const location = useLocation();
  return <ErrorBoundaryInner locationKey={location.key}>{children}</ErrorBoundaryInner>;
}
