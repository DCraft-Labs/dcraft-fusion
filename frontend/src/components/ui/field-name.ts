import { createContext } from "react";

/** The label of the field around a control, for a control that shows only its value, such as a filter. */
export const FieldName = createContext<string | undefined>(undefined);
