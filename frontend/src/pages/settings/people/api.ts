import { useQuery } from "@tanstack/react-query";
import { get } from "@/pages/platform/api";
import { useAuthStore } from "@/stores/auth-store";

export interface Person {
  user_id: string;
  username: string;
  email: string;
  name: string | null;
  is_active: boolean;
  is_superuser: boolean;
  bank_id: string | null;
  of_installation: boolean;
  roles: string[];
  last_login_at: string | null;
}

export interface ReadyRole {
  name: string;
  label: string;
  description: string | null;
}

export interface Customer {
  bank_id: string;
  name: string | null;
  people: number;
}

/** Only administrators may read these. */
export const useIsAdministrator = () => useAuthStore((s) => !!s.user?.is_superuser);

export const usePeople = (enabled = true) =>
  useQuery({ queryKey: ["people", "list"], queryFn: () => get<Person[]>("/people"), enabled });
export const useRoles = () => useQuery({ queryKey: ["people", "roles"], queryFn: () => get<ReadyRole[]>("/people/roles") });
export const useCustomers = () => useQuery({ queryKey: ["people", "customers"], queryFn: () => get<Customer[]>("/people/customers") });

export const customerName = (id: string | null, customers: Customer[] | undefined) =>
  id ? customers?.find((c) => c.bank_id === id)?.name ?? `Customer ${id.slice(0, 8)}` : null;
