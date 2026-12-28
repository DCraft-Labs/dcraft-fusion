import { useQuery } from "@tanstack/react-query";
import { get } from "../api";

export interface TokenSums {
  calls: number;
  input_tokens: number;
  /** Part of input_tokens. */
  cached_tokens: number;
  output_tokens: number;
  usd: number;
  /** Calls without a price. */
  unpriced: number;
}
export type ModelRow = TokenSums & { model: string };
export type CallerRow = TokenSums & { caller: string; person: string | null };
export type TeamRow = TokenSums & { team: string };

export const useTokens = (days: number) =>
  useQuery({ queryKey: ["platform", "cost", "tokens", days], queryFn: () => get<{ models: ModelRow[]; callers: CallerRow[]; teams: TeamRow[] }>("/cost/tokens", { days }) });
