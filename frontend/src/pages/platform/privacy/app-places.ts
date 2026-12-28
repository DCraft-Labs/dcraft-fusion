/** What each application needs, and what is sent for it. */
import type { AppWay } from "./api-more";

export type AppSettings = Record<string, string | number | boolean>;

export const APP_ABOUT: Record<AppWay, string> = {
  hubspot: "The contacts with the person's e-mail address are deleted for good with HubSpot's GDPR delete, after a second person has approved them. HubSpot may take up to 30 days.",
  stripe: "The customers with the person's e-mail address are deleted after a second person has approved them. Charges and invoices stay with Stripe; with the redaction job, most charges lose the details.",
  salesforce: "The records with the person's e-mail address are hard-deleted after a second person has approved them. The user of this login needs the permission Bulk API Hard Delete.",
  atlassian: "The managed account with the person's address is deleted after a second person has approved it; Atlassian removes it 14 days later. What the person wrote in Jira and Confluence stays.",
};

export const LOGIN: Record<AppWay, { secret: string; fields: [string, string, string][] }> = {
  hubspot: { secret: "Token of a private app", fields: [] },
  stripe: { secret: "Restricted key (rk_…)", fields: [] },
  salesforce: { secret: "Client secret", fields: [["url", "My Domain address", "https://"], ["client_id", "Client ID", ""]] },
  atlassian: { secret: "API key of an organisation admin", fields: [["org_id", "Organisation ID", ""]] },
};

/** The settings that are sent for this way. */
export const appSettings = (way: AppWay, settings: AppSettings): AppSettings => ({
  ...Object.fromEntries(LOGIN[way].fields.map(([key]) => [key, String(settings[key] ?? "").trim()])),
  ...(way === "stripe" ? { redaction: !!settings.redaction } : {}),
});

export const appReady = (way: AppWay, settings: AppSettings, secret: string, hasLogin: boolean) =>
  LOGIN[way].fields.every(([key]) => !!String(settings[key] ?? "").trim()) && (!!secret || hasLogin);
