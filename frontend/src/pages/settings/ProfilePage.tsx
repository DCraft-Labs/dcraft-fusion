import { useState, type FormEvent, type KeyboardEvent } from "react";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { Monitor, Moon, Sun } from "lucide-react";
import { useWhenChanged } from "@/hooks/use-when-changed";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { useUnsavedGuard } from "@/pages/connections/components/unsaved-guard";
import { useThemeStore } from "@/stores/theme-store";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Section } from "@/components/ui/section";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Badge } from "@/components/ui/badge";
import { InlineAlert } from "@/components/ui/inline-alert";
import { KeyValue } from "@/components/ui/key-value";
import { RelativeTime } from "@/components/ui/relative-time";
import { Skeleton } from "@/components/ui/skeleton";
import { WizardFooter } from "@/components/ui/wizard-footer";
import { cn } from "@/lib/utils";

const THEME_OPTIONS = [
  { value: "dark", label: "Dark", icon: Moon },
  { value: "light", label: "Light", icon: Sun },
  { value: "system", label: "System", icon: Monitor },
] as const;

export function ProfilePage() {
  const queryClient = useQueryClient();
  const { preference, setPreference } = useThemeStore();

  const { data: user, isLoading } = useQuery({
    queryKey: ["auth", "me"],
    queryFn: () => api.get("/auth/me").then((r) => r.data),
  });

  const [form, setForm] = useState({ first_name: "", last_name: "", email: "" });
  const [baseline, setBaseline] = useState({ first_name: "", last_name: "", email: "" });

  useWhenChanged([user], () => {
    // A background refetch must not overwrite what was typed.
    if (!user || JSON.stringify(form) !== JSON.stringify(baseline)) return;
    const next = {
      first_name: user.first_name ?? user.name?.split(" ")[0] ?? "",
      last_name: user.last_name ?? user.name?.split(" ").slice(1).join(" ") ?? "",
      email: user.email ?? "",
    };
    setForm(next);
    setBaseline(next);
  });

  const updateMutation = useMutation({
    mutationFn: () =>
      api.patch("/auth/me", {
        first_name: form.first_name.trim(),
        last_name: form.last_name.trim(),
        ...(user?.is_superuser && { email: form.email.trim() }),
      }),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["auth", "me"] });
      const saved = {
        first_name: form.first_name.trim(),
        last_name: form.last_name.trim(),
        email: form.email.trim(),
      };
      setForm(saved);
      setBaseline(saved);
    },
  });

  const isDirty =
    form.first_name !== baseline.first_name ||
    form.last_name !== baseline.last_name ||
    form.email !== baseline.email;

  const { dialog: leaveDialog } = useUnsavedGuard(isDirty);

  /** Arrow keys move through the theme radio group, as with native radio buttons. */
  const onThemeKeyDown = (e: KeyboardEvent<HTMLDivElement>) => {
    const move = { ArrowRight: 1, ArrowDown: 1, ArrowLeft: -1, ArrowUp: -1 }[e.key];
    if (!move) return;
    e.preventDefault();
    const radios = [...e.currentTarget.querySelectorAll<HTMLButtonElement>('[role="radio"]')];
    const next = radios[(radios.indexOf(e.target as HTMLButtonElement) + move + radios.length) % radios.length];
    next.focus();
    next.click();
  };

  const emailInvalid = form.email.trim() !== "" && !/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(form.email.trim());

  const onSubmit = (e: FormEvent) => {
    e.preventDefault();
    if (emailInvalid || !isDirty) return;
    updateMutation.mutate();
  };

  return (
    <Page width="narrow">
      <PageHeader
        back={{ to: "/settings", label: "Settings" }}
        title="Profile"
        meta={
          user ? (
            <>
              {user.username && <span className="font-mono text-xs text-muted-foreground">@{user.username}</span>}
              {user.role && <Badge variant="mono">{user.role}</Badge>}
            </>
          ) : undefined
        }
      />

      {isLoading ? (
        <div className="space-y-6">
          <Skeleton className="h-32 w-full" />
          <Skeleton className="h-24 w-full" />
        </div>
      ) : (
        <form onSubmit={onSubmit} noValidate className="space-y-8">
          {updateMutation.isSuccess && !isDirty && (
            <InlineAlert tone="success" title="Profile saved" onDismiss={() => updateMutation.reset()} />
          )}
          {updateMutation.isError && (
            <InlineAlert tone="error" title="Couldn't save profile">
              {formatApiDetail(updateMutation.error)}
            </InlineAlert>
          )}

          <Section title="Personal details">
            <div className="space-y-4">
              <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
                <div className="space-y-1.5">
                  <Label htmlFor="prof-first">First name</Label>
                  <Input
                    id="prof-first"
                    value={form.first_name}
                    onChange={(e) => setForm({ ...form, first_name: e.target.value })}
                    autoComplete="given-name"
                  />
                </div>
                <div className="space-y-1.5">
                  <Label htmlFor="prof-last">Last name</Label>
                  <Input
                    id="prof-last"
                    value={form.last_name}
                    onChange={(e) => setForm({ ...form, last_name: e.target.value })}
                    autoComplete="family-name"
                  />
                </div>
              </div>

              <div className="space-y-1.5">
                <Label htmlFor="prof-email">Email</Label>
                <Input
                  id="prof-email"
                  type="email"
                  value={form.email}
                  onChange={(e) => setForm({ ...form, email: e.target.value })}
                  autoComplete="email"
                  aria-invalid={emailInvalid}
                  aria-describedby={user?.is_superuser ? undefined : "prof-email-help"}
                  disabled={!user?.is_superuser}
                />
                {!user?.is_superuser && (
                  <p id="prof-email-help" className="text-xs text-muted-foreground">
                    Only an administrator can change it, because it decides which data you may see.
                  </p>
                )}
                {emailInvalid && <p className="text-xs text-destructive">Enter a valid email address.</p>}
              </div>
            </div>
          </Section>

          <Section title="Appearance" description="Stored in this browser and applied immediately.">
            <div role="radiogroup" aria-label="Theme" onKeyDown={onThemeKeyDown} className="grid grid-cols-3 gap-2 sm:max-w-sm">
              {THEME_OPTIONS.map(({ value, label, icon: Icon }) => {
                const active = preference === value;
                return (
                  <button
                    key={value}
                    type="button"
                    role="radio"
                    aria-checked={active}
                    tabIndex={active ? 0 : -1}
                    onClick={() => setPreference(value)}
                    className={cn(
                      "flex h-10 items-center justify-center gap-2 rounded-md border text-ui font-medium transition-colors",
                      active
                        ? "border-primary bg-primary/12 text-foreground"
                        : "border-border-strong bg-surface-1 text-muted-foreground hover:text-foreground",
                    )}
                  >
                    <Icon className="size-4" aria-hidden="true" />
                    {label}
                  </button>
                );
              })}
            </div>
          </Section>

          {user && (
            <Section title="Account">
              <KeyValue
                columns={3}
                items={[
                  { label: "Username", value: user.username, mono: true },
                  { label: "Role", value: user.role },
                  { label: "Last sign-in", value: user.last_login_at ? <RelativeTime date={user.last_login_at} /> : undefined },
                ]}
              />
            </Section>
          )}

          <WizardFooter
            meta={isDirty ? "Unsaved changes" : undefined}
            start={
              isDirty ? (
                <Button type="button" variant="outline" onClick={() => setForm(baseline)}>
                  Discard
                </Button>
              ) : undefined
            }
          >
            <Button type="submit" loading={updateMutation.isPending} disabled={!isDirty || emailInvalid}>
              Save changes
            </Button>
          </WizardFooter>
        </form>
      )}
      {leaveDialog}
    </Page>
  );
}
