import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { get } from "../api";

export type Cloud = "aws" | "azure" | "gcp";
export type TransferKind = "zones" | "regions" | "internet" | "gateway" | "other";

export interface Bill {
  cost_bill_id: string;
  name: string;
  cloud: Cloud;
  tag: string;
  config: Record<string, string>;
  read_at: string | null;
  error: string | null;
}

export interface BillInput {
  name: string;
  cloud: Cloud;
  tag: string;
  secret: string;
  config: Record<string, string>;
}

export interface TransferRow {
  connection_id: string | null;
  connection: string | null;
  /** How the connection was found. */
  basis: "tag" | "resource" | null;
  /** Connections that use this resource. */
  shared_by: number;
  resource: string | null;
  service: string;
  currency: string;
  amount: number;
  gb: number;
  kinds: { kind: TransferKind; route: string; gb: number | null; amount: number }[];
}

export interface Transfers {
  totals: { kind: TransferKind; currency: string; gb: number | null; amount: number }[];
  connections: TransferRow[];
  others: TransferRow[];
}

export const CLOUD_LABEL: Record<Cloud, string> = { aws: "AWS", azure: "Azure", gcp: "Google Cloud" };
export const KIND_LABEL: Record<TransferKind, string> = {
  zones: "Between zones",
  regions: "Between regions",
  internet: "To the internet",
  gateway: "Through NAT and other gateways",
  other: "Other transfer",
};

/** In the currency of the bill. Amounts are never converted. */
export const money = (v: number, currency: string) => {
  try {
    return v.toLocaleString("en-US", { style: "currency", currency });
  } catch {
    return `${v.toFixed(2)} ${currency}`; // not a currency code
  }
};

const KEY = ["platform", "cost", "bills"];
export const useBills = () => useQuery({ queryKey: KEY, queryFn: () => get<Bill[]>("/cost/bills"), refetchInterval: 15_000 });
export const useTransfers = (days: number) =>
  useQuery({ queryKey: ["platform", "cost", "transfers", days], queryFn: () => get<Transfers>("/cost/transfers", { days }), refetchInterval: 60_000 });

function useBillChange<T>(change: (input: T) => Promise<unknown>, done: string, failed?: string) {
  const client = useQueryClient();
  return useMutation({
    mutationFn: change,
    onSuccess: () => {
      notify.success(done);
      void client.invalidateQueries({ queryKey: ["platform", "cost", "transfers"] });
      return client.invalidateQueries({ queryKey: KEY });
    },
    onError: (e) => { if (failed) notify.error(failed, { description: formatApiDetail(e) }); },
  });
}

export const useAddBill = () => useBillChange((b: BillInput) => api.post("/cost/bills", b), "Bill added. It is read within a minute");
export const useNewSecret = () =>
  useBillChange((b: { id: string; secret: string }) => api.put(`/cost/bills/${b.id}/secret`, { secret: b.secret }), "Saved. The bill is read again now");
export const useReadBill = () => useBillChange((id: string) => api.post(`/cost/bills/${id}/read`), "The bill is read again within a minute", "Couldn't read the bill");
export const useRemoveBill = () => useBillChange((id: string) => api.delete(`/cost/bills/${id}`), "Bill removed", "Couldn't remove the bill");
