export interface Assessed {
  connection_id: string;
  connection: string;
  place: string;
  from: string;
  from_countries: string[];
  to: string;
  to_countries: string[];
  personal_columns: string[];
  kinds: string[];
  /** Null: the columns are not known. */
  unchecked: number | null;
  needed: boolean;
  state: "none" | "changed" | "overdue" | "soon" | "approved";
  review_on: string | null;
  approved_id: string | null;
  open: "draft" | "asked" | null;
}

export const ASSESSMENTS = ["platform", "residency", "assessments"];
