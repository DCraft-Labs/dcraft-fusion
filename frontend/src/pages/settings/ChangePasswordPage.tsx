import { useState, type FormEvent } from "react";
import { useMutation } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Section } from "@/components/ui/section";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Progress } from "@/components/ui/progress";
import { WizardFooter } from "@/components/ui/wizard-footer";

// Mirrors PasswordChangeRequest on the server.
const PASSWORD_RULES: [string, (pw: string) => boolean][] = [
  ["at least 8 characters", (pw) => pw.length >= 8],
  ["an uppercase letter", (pw) => /\p{Lu}/u.test(pw)],
  ["a lowercase letter", (pw) => /\p{Ll}/u.test(pw)],
  ["a digit", (pw) => /\p{Nd}/u.test(pw)],
];

function passwordStrength(pw: string): { label: string; value: number; tone: "failed" | "lagging" | "healthy" } {
  const missing = PASSWORD_RULES.filter(([, ok]) => !ok(pw)).map(([rule]) => rule);
  if (missing.length) return { label: `Still needs ${missing.join(", ")}`, value: 25, tone: "failed" };
  const classes = [/[A-Z]/, /[a-z]/, /[0-9]/, /[^A-Za-z0-9]/].filter((re) => re.test(pw)).length;
  if (classes >= 4 && pw.length >= 12) return { label: "Strong", value: 100, tone: "healthy" };
  if (classes >= 3 && pw.length >= 10) return { label: "Good", value: 75, tone: "healthy" };
  if (classes >= 2) return { label: "Fair", value: 50, tone: "lagging" };
  return { label: "Weak", value: 25, tone: "failed" };
}

export function ChangePasswordPage() {
  const [form, setForm] = useState({ current_password: "", new_password: "", confirm_password: "" });
  const [submitted, setSubmitted] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const mutation = useMutation({
    mutationFn: () =>
      api.post("/auth/change-password", {
        current_password: form.current_password,
        new_password: form.new_password,
      }),
    onSuccess: () => {
      setForm({ current_password: "", new_password: "", confirm_password: "" });
      setSubmitted(false);
      setError(null);
    },
    onError: (err) => setError(formatApiDetail(err)),
  });

  const strength = form.new_password ? passwordStrength(form.new_password) : null;
  const mismatch = form.confirm_password !== "" && form.new_password !== form.confirm_password;
  const meetsRules = PASSWORD_RULES.every(([, ok]) => ok(form.new_password));
  const invalidNew = submitted && !meetsRules;
  const currentMissing = submitted && !form.current_password;
  const canSubmit =
    form.current_password.length > 0 &&
    meetsRules &&
    form.new_password === form.confirm_password;

  const onSubmit = (e: FormEvent) => {
    e.preventDefault();
    setSubmitted(true);
    setError(null);
    if (!canSubmit) return;
    mutation.mutate();
  };

  return (
    <Page width="narrow">
      <PageHeader
        back={{ to: "/settings", label: "Settings" }}
        title="Change password"
        description="Use at least 8 characters with an uppercase letter, a lowercase letter and a digit."
      />

      <form onSubmit={onSubmit} noValidate className="space-y-8">
        {error && <InlineAlert tone="error" title="Password not changed">{error}</InlineAlert>}
        {mutation.isSuccess && (
          <InlineAlert tone="success" title="Password updated" onDismiss={() => mutation.reset()}>
            Your new password is active for future sign-ins.
          </InlineAlert>
        )}

        <Section title="Credentials">
          <div className="space-y-4 sm:max-w-md">
            <div className="space-y-1.5">
              <Label htmlFor="pw-current" required>Current password</Label>
              <Input
                id="pw-current"
                type="password"
                autoComplete="current-password"
                value={form.current_password}
                onChange={(e) => setForm({ ...form, current_password: e.target.value })}
                aria-invalid={currentMissing}
                required
              />
              {currentMissing && <p className="text-xs text-destructive">Enter your current password.</p>}
            </div>

            <div className="space-y-1.5">
              <Label htmlFor="pw-new" required>New password</Label>
              <Input
                id="pw-new"
                type="password"
                autoComplete="new-password"
                value={form.new_password}
                onChange={(e) => setForm({ ...form, new_password: e.target.value })}
                aria-invalid={invalidNew}
                aria-describedby={strength || invalidNew ? "pw-new-rules" : undefined}
                required
              />
              {strength && (
                <div className="space-y-1 pt-1">
                  <Progress value={strength.value} tone={strength.tone} size="xs" label="Password strength" />
                  <p id="pw-new-rules" className="text-xs text-muted-foreground">{strength.label}</p>
                </div>
              )}
              {invalidNew && !strength && <p id="pw-new-rules" className="text-xs text-destructive">Enter a new password.</p>}
            </div>

            <div className="space-y-1.5">
              <Label htmlFor="pw-confirm" required>Confirm new password</Label>
              <Input
                id="pw-confirm"
                type="password"
                autoComplete="new-password"
                value={form.confirm_password}
                onChange={(e) => setForm({ ...form, confirm_password: e.target.value })}
                aria-invalid={mismatch}
                required
              />
              {mismatch && <p className="text-xs text-destructive">Passwords don't match.</p>}
            </div>
          </div>
        </Section>

        <WizardFooter>
          <Button type="submit" loading={mutation.isPending} disabled={mismatch}>
            Update password
          </Button>
        </WizardFooter>
      </form>
    </Page>
  );
}
