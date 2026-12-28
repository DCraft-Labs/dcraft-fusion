import type { LucideIcon } from "lucide-react";
import {
  LayoutDashboard,
  Cable,
  Database,
  HardDrive,
  Activity,
  Inbox,
  GitBranch,
  Bell,
  Cpu,
  Settings,
  Plug,
  User,
  Gauge,
  Users,
  KeyRound,
  Wrench,
  UserX,
  Coins,
  Bot,
  MapPin,
  ListChecks,
  Tags,
  IdCard,
  ScrollText,
  TextSearch,
  Waypoints,
  FileCheck2,
  Scale,
} from "lucide-react";

export interface NavItem {
  to: string;
  label: string;
  icon: LucideIcon;
  /** Extra search terms for the command palette. */
  keywords?: string;
}

export interface NavGroup {
  title: string;
  items: NavItem[];
}

/**
 * The sidebar: the core (Pipelines, Observe), the modules, then what goes over all of them. Every screen is here
 * once, or is reached from one that is (the parts of Settings).
 */
export const NAV_GROUPS: NavGroup[] = [
  {
    title: "Overview",
    items: [{ to: "/dashboard", label: "Dashboard", icon: LayoutDashboard, keywords: "home overview health" }],
  },
  {
    title: "Copying",
    items: [
      { to: "/connections", label: "Connections", icon: Cable, keywords: "pipelines cdc streams" },
      { to: "/sources", label: "Sources", icon: Database, keywords: "mongodb postgres mysql" },
      { to: "/destinations", label: "Destinations", icon: HardDrive, keywords: "iceberg sink lakehouse" },
    ],
  },
  {
    title: "Observe",
    items: [
      { to: "/monitoring", label: "Monitoring", icon: Activity, keywords: "lag throughput workers metrics" },
      { to: "/dlq", label: "Dead letter queue", icon: Inbox, keywords: "dlq errors failed events" },
      { to: "/schema-evolution", label: "Schema evolution", icon: GitBranch, keywords: "ddl columns drift" },
      { to: "/alerts", label: "Alerts", icon: Bell, keywords: "rules channels notifications" },
    ],
  },
  {
    title: "Modules",
    items: [
      { to: "/upkeep", label: "Upkeep", icon: Wrench, keywords: "iceberg compaction snapshots small files health" },
      { to: "/privacy", label: "Privacy", icon: UserX, keywords: "erasure erase gdpr dpdp legal hold certificate" },
      { to: "/comparisons", label: "Comparisons", icon: Scale, keywords: "proof compare copy source debezium airbyte repair schedule" },
      { to: "/cost", label: "Cost", icon: Coins, keywords: "waste spend snowflake databricks trino budget" },
      { to: "/residency", label: "Residency", icon: MapPin, keywords: "region country engines personal data" },
      { to: "/ai-access", label: "AI access", icon: Bot, keywords: "agents mcp tools masking findings" },
      { to: "/ai-search", label: "AI search", icon: TextSearch, keywords: "vector documents rights embedding model leak scan pgvector qdrant" },
      { to: "/agents", label: "Agents", icon: IdCard, keywords: "ai agent owner register" },
    ],
  },
  {
    title: "Governance",
    items: [
      { to: "/policies", label: "Policies", icon: ListChecks, keywords: "rules watch enforce limits" },
      { to: "/column-tags", label: "Column tags", icon: Tags, keywords: "personal sensitive financial pii scan" },
      { to: "/lineage", label: "Lineage", icon: Waypoints, keywords: "column origin from to owner responsible openlineage" },
      { to: "/contracts", label: "Data contracts", icon: FileCheck2, keywords: "contract schema rules allowed values odcs quality" },
      { to: "/evidence", label: "Evidence", icon: ScrollText, keywords: "audit ledger history" },
    ],
  },
  {
    title: "System",
    items: [
      { to: "/connectors", label: "Connectors", icon: Plug, keywords: "plugins drivers types" },
      { to: "/settings", label: "Settings", icon: Settings, keywords: "profile password account people usage resource compute" },
    ],
  },
];

/** Destinations reachable from the command palette but not shown in the sidebar. */
export const PALETTE_EXTRA: NavItem[] = [
  { to: "/resource-config", label: "Resource config", icon: Cpu, keywords: "compute pool workers capacity" },
  { to: "/settings/people", label: "People", icon: Users, keywords: "users roles customers administrator invite" },
  { to: "/settings/usage", label: "Usage of this product", icon: Gauge, keywords: "rows tables seats modules report month customers" },
  { to: "/settings/profile", label: "Profile", icon: User, keywords: "account me" },
  { to: "/settings/password", label: "Change password", icon: KeyRound, keywords: "security" },
];

export interface CreateAction {
  to: string;
  label: string;
  icon: LucideIcon;
}

export const CREATE_ACTIONS: CreateAction[] = [
  { to: "/connections/new", label: "Create connection", icon: Cable },
  { to: "/sources/new", label: "Create source", icon: Database },
  { to: "/destinations/new", label: "Create destination", icon: HardDrive },
  { to: "/policies/new", label: "Add a rule", icon: ListChecks },
];

/** Flattened list of every navigable item for the palette and breadcrumbs. */
export const ALL_NAV_ITEMS: NavItem[] = [...NAV_GROUPS.flatMap((g) => g.items), ...PALETTE_EXTRA];
