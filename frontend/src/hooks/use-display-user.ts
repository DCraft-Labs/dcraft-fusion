import { useAuthStore } from "@/stores/auth-store";

function initials(name: string) {
  const parts = name.trim().split(/\s+/).filter(Boolean);
  if (parts.length === 0) return "?";
  return (parts[0][0] + (parts.length > 1 ? parts[parts.length - 1][0] : "")).toUpperCase();
}

export function useDisplayUser() {
  const user = useAuthStore((s) => s.user);
  const name =
    [user?.first_name, user?.last_name].filter(Boolean).join(" ") || user?.name || user?.username || "Account";
  return { user, name, initials: initials(name), role: user?.role, email: user?.email };
}
