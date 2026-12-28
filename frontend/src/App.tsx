import { lazy, Suspense, useEffect, type ComponentType } from "react";
import { Routes, Route, Navigate, useLocation } from "react-router-dom";
import { useAuthStore } from "@/stores/auth-store";
import { MainLayout } from "@/components/layout/MainLayout";
import { forgetReturnTo, rememberReturnTo } from "@/pages/auth/return-to";
// Loaded up front: its Back/Forward listener must be added before the router's.
import "@/pages/connections/components/unsaved-guard";

const RELOAD_KEY = "fusion-chunk-reload";

/**
 * Lazy-load a named page export. If a chunk fails to load (typically a stale
 * tab after a deploy), reload once to pick up the new asset manifest.
 */
function page<M extends Record<string, unknown>, K extends keyof M>(load: () => Promise<M>, key: K) {
  return lazy(async () => {
    try {
      const mod = await load();
      sessionStorage.removeItem(RELOAD_KEY);
      return { default: mod[key] as unknown as ComponentType };
    } catch (err) {
      if (!sessionStorage.getItem(RELOAD_KEY)) {
        sessionStorage.setItem(RELOAD_KEY, "1");
        window.location.reload();
        return new Promise<never>(() => {});
      }
      throw err;
    }
  });
}

const LoginPage = page(() => import("@/pages/auth/LoginPage"), "LoginPage");
const RegisterPage = page(() => import("@/pages/auth/RegisterPage"), "RegisterPage");
const ForgotPasswordPage = page(() => import("@/pages/auth/ForgotPasswordPage"), "ForgotPasswordPage");
const DashboardPage = page(() => import("@/pages/dashboard/DashboardPage"), "DashboardPage");
const SourcesPage = page(() => import("@/pages/sources/SourcesPage"), "SourcesPage");
const SourceDetailPage = page(() => import("@/pages/sources/SourceDetailPage"), "SourceDetailPage");
const CreateSourceWizard = page(() => import("@/pages/sources/CreateSourceWizard"), "CreateSourceWizard");
const EditSourcePage = page(() => import("@/pages/sources/EditSourcePage"), "EditSourcePage");
const NewSourceSystemPage = page(() => import("@/pages/connect/NewSystemPage"), "NewSourceSystemPage");
const NewDestinationSystemPage = page(() => import("@/pages/connect/NewSystemPage"), "NewDestinationSystemPage");
const DestinationsPage = page(() => import("@/pages/destinations/DestinationsPage"), "DestinationsPage");
const DestinationDetailPage = page(() => import("@/pages/destinations/DestinationDetailPage"), "DestinationDetailPage");
const CreateDestinationWizard = page(() => import("@/pages/destinations/CreateDestinationWizard"), "CreateDestinationWizard");
const EditDestinationPage = page(() => import("@/pages/destinations/EditDestinationPage"), "EditDestinationPage");
const ConnectionsPage = page(() => import("@/pages/connections/ConnectionsPage"), "ConnectionsPage");
const ConnectionDetailPage = page(() => import("@/pages/connections/ConnectionDetailPage"), "ConnectionDetailPage");
const CreateConnectionWizard = page(() => import("@/pages/connections/CreateConnectionWizard"), "CreateConnectionWizard");
const EditConnectionPage = page(() => import("@/pages/connections/EditConnectionPage"), "EditConnectionPage");
const AlertsPage = page(() => import("@/pages/alerts/AlertsPage"), "AlertsPage");
const AlertDetailPage = page(() => import("@/pages/alerts/AlertDetailPage"), "AlertDetailPage");
const AlertRulesPage = page(() => import("@/pages/alerts/AlertRulesPage"), "AlertRulesPage");
const AlertRuleDetailPage = page(() => import("@/pages/alerts/AlertRuleDetailPage"), "AlertRuleDetailPage");
const CreateAlertRulePage = page(() => import("@/pages/alerts/CreateAlertRulePage"), "CreateAlertRulePage");
const AlertChannelsPage = page(() => import("@/pages/alerts/AlertChannelsPage"), "AlertChannelsPage");
const AlertChannelDetailPage = page(() => import("@/pages/alerts/AlertChannelDetailPage"), "AlertChannelDetailPage");
const CreateAlertChannelPage = page(() => import("@/pages/alerts/CreateAlertChannelPage"), "CreateAlertChannelPage");
const AlertEscalationPage = page(() => import("@/pages/alerts/AlertEscalationPage"), "AlertEscalationPage");
const AlertSuppressionsPage = page(() => import("@/pages/alerts/AlertSuppressionsPage"), "AlertSuppressionsPage");
const MonitoringPage = page(() => import("@/pages/monitoring/MonitoringPage"), "MonitoringPage");
const WorkersPage = page(() => import("@/pages/monitoring/WorkersPage"), "WorkersPage");
const ConnectionHealthPage = page(() => import("@/pages/monitoring/ConnectionHealthPage"), "ConnectionHealthPage");
const SchemaEvolutionPage = page(() => import("@/pages/schema-evolution/SchemaEvolutionPage"), "SchemaEvolutionPage");
const ConnectionSchemaPage = page(() => import("@/pages/schema-evolution/ConnectionSchemaPage"), "ConnectionSchemaPage");
const SettingsPage = page(() => import("@/pages/settings/SettingsPage"), "SettingsPage");
const ProfilePage = page(() => import("@/pages/settings/ProfilePage"), "ProfilePage");
const ChangePasswordPage = page(() => import("@/pages/settings/ChangePasswordPage"), "ChangePasswordPage");
const PeoplePage = page(() => import("@/pages/settings/people/PeoplePage"), "PeoplePage");
const ResourceConfigPage = page(() => import("@/pages/settings/ResourceConfigPage"), "ResourceConfigPage");
const DLQPage = page(() => import("@/pages/dlq/DLQPage"), "DLQPage");
const DLQDetailPage = page(() => import("@/pages/dlq/DLQDetailPage"), "DLQDetailPage");
const ConnectorsPage = page(() => import("@/pages/connectors/ConnectorsPage"), "ConnectorsPage");
const ConnectorDetailPage = page(() => import("@/pages/connectors/ConnectorDetailPage"), "ConnectorDetailPage");
const UpkeepPage = page(() => import("@/pages/platform/upkeep/UpkeepPage"), "UpkeepPage");
const UpkeepTablePage = page(() => import("@/pages/platform/upkeep/UpkeepTablePage"), "UpkeepTablePage");
const PrivacyPage = page(() => import("@/pages/platform/privacy/PrivacyPage"), "PrivacyPage");
const ErasurePage = page(() => import("@/pages/platform/privacy/ErasurePage"), "ErasurePage");
const ComparisonsPage = page(() => import("@/pages/platform/proofs/ComparisonsPage"), "ComparisonsPage");
const ComparisonPage = page(() => import("@/pages/platform/proofs/RunPage"), "RunPage");
const UsagePage = page(() => import("@/pages/platform/cost/UsagePage"), "UsagePage");
const CostPage = page(() => import("@/pages/platform/cost/CostPage"), "CostPage");
const AccessPage = page(() => import("@/pages/platform/access/AccessPage"), "AccessPage");
const SearchPage = page(() => import("@/pages/connect/search/SearchPage"), "SearchPage");
const CollectionPage = page(() => import("@/pages/connect/search/CollectionPage"), "CollectionPage");
const ModelPage = page(() => import("@/pages/connect/search/ModelPage"), "ModelPage");
const ResidencyPage = page(() => import("@/pages/platform/residency/ResidencyPage"), "ResidencyPage");
const LineagePage = page(() => import("@/pages/platform/lineage/LineagePage"), "LineagePage");
const LineageTablePage = page(() => import("@/pages/platform/lineage/LineageTablePage"), "LineageTablePage");
const ContractsPage = page(() => import("@/pages/platform/contracts/ContractsPage"), "ContractsPage");
const ContractPage = page(() => import("@/pages/platform/contracts/ContractPage"), "ContractPage");
const PoliciesPage = page(() => import("@/pages/platform/policies/PoliciesPage"), "PoliciesPage");
const PolicyPage = page(() => import("@/pages/platform/policies/PolicyPage"), "PolicyPage");
const CreatePolicyPage = page(() => import("@/pages/platform/policies/PolicyFormPage"), "CreatePolicyPage");
const EditPolicyPage = page(() => import("@/pages/platform/policies/PolicyFormPage"), "EditPolicyPage");
const TagsPage = page(() => import("@/pages/platform/tags/TagsPage"), "TagsPage");
const TableTagsPage = page(() => import("@/pages/platform/tags/TableTagsPage"), "TableTagsPage");
const AgentsPage = page(() => import("@/pages/platform/agents/AgentsPage"), "AgentsPage");
const EvidencePage = page(() => import("@/pages/platform/evidence/EvidencePage"), "EvidencePage");

// Signing out on purpose should not send the next sign-in back to the same page.
let signedOut = false;
const signOut = useAuthStore.getState().logout;
useAuthStore.setState({
  logout: () => {
    signedOut = true;
    forgetReturnTo();
    signOut();
  },
});

function ProtectedRoute({ children }: { children: React.ReactNode }) {
  const isAuthenticated = useAuthStore((s) => s.isAuthenticated);
  const { pathname, search, hash } = useLocation();
  const here = pathname + search + hash;

  useEffect(() => {
    if (!isAuthenticated) return;
    signedOut = false;
    rememberReturnTo(here);
  }, [isAuthenticated, here]);

  if (!isAuthenticated) return <Navigate to="/login" replace state={signedOut ? null : { from: here }} />;
  return <>{children}</>;
}

/** Auth routes load their own chunk; hold the themed background meanwhile. */
function AuthFallback() {
  return <div className="min-h-dvh bg-background" aria-busy="true" />;
}

export default function App() {
  return (
    <Suspense fallback={<AuthFallback />}>
      <Routes>
        <Route path="/login" element={<LoginPage />} />
        <Route path="/register" element={<RegisterPage />} />
        <Route path="/forgot-password" element={<ForgotPasswordPage />} />
        <Route
          path="/*"
          element={
            <ProtectedRoute>
              <MainLayout />
            </ProtectedRoute>
          }
        >
          {/* Connections-first landing; Dashboard stays in nav. */}
          <Route index element={<Navigate to="/connections" replace />} />
          <Route path="dashboard" element={<DashboardPage />} />
          {/* Resource Config is forced on first login until saved (gate in MainLayout). */}
          <Route path="resource-config" element={<ResourceConfigPage />} />
          {/* Connectors */}
          <Route path="connectors" element={<ConnectorsPage />} />
          <Route path="connectors/:id" element={<ConnectorDetailPage />} />
          {/* Sources */}
          <Route path="sources" element={<SourcesPage />} />
          <Route path="sources/new" element={<CreateSourceWizard />} />
          <Route path="sources/new/:type" element={<NewSourceSystemPage />} />
          <Route path="sources/:id" element={<SourceDetailPage />} />
          <Route path="sources/:id/edit" element={<EditSourcePage />} />
          {/* Destinations */}
          <Route path="destinations" element={<DestinationsPage />} />
          <Route path="destinations/new" element={<CreateDestinationWizard />} />
          <Route path="destinations/new/:type" element={<NewDestinationSystemPage />} />
          <Route path="destinations/:id" element={<DestinationDetailPage />} />
          <Route path="destinations/:id/edit" element={<EditDestinationPage />} />
          {/* Connections */}
          <Route path="connections" element={<ConnectionsPage />} />
          <Route path="connections/new" element={<CreateConnectionWizard />} />
          <Route path="connections/:id" element={<ConnectionDetailPage />} />
          <Route path="connections/:id/edit" element={<EditConnectionPage />} />
          {/* Alerts */}
          <Route path="alerts" element={<AlertsPage />} />
          <Route path="alerts/:id" element={<AlertDetailPage />} />
          <Route path="alerts/rules" element={<AlertRulesPage />} />
          <Route path="alerts/rules/new" element={<CreateAlertRulePage />} />
          <Route path="alerts/rules/:id" element={<AlertRuleDetailPage />} />
          <Route path="alerts/channels" element={<AlertChannelsPage />} />
          <Route path="alerts/channels/new" element={<CreateAlertChannelPage />} />
          <Route path="alerts/channels/:id" element={<AlertChannelDetailPage />} />
          <Route path="alerts/escalation" element={<AlertEscalationPage />} />
          <Route path="alerts/suppressions" element={<AlertSuppressionsPage />} />
          {/* Monitoring */}
          <Route path="monitoring" element={<MonitoringPage />} />
          <Route path="monitoring/workers" element={<WorkersPage />} />
          <Route path="monitoring/connections/:id" element={<ConnectionHealthPage />} />
          {/* Schema Evolution */}
          <Route path="schema-evolution" element={<SchemaEvolutionPage />} />
          <Route path="schema-evolution/:connectionId" element={<ConnectionSchemaPage />} />
          {/* Settings */}
          <Route path="settings" element={<SettingsPage />} />
          <Route path="settings/profile" element={<ProfilePage />} />
          <Route path="settings/password" element={<ChangePasswordPage />} />
          <Route path="settings/people" element={<PeoplePage />} />
          <Route path="settings/usage" element={<UsagePage />} />
          {/* DLQ */}
          <Route path="dlq" element={<DLQPage />} />
          <Route path="dlq/:connectionId" element={<DLQDetailPage />} />
          {/* Unknown in-shell paths redirect to the hub instead of a blank screen. */}
          <Route path="upkeep" element={<UpkeepPage />} />
          <Route path="upkeep/:tableRef" element={<UpkeepTablePage />} />

          <Route path="privacy" element={<PrivacyPage />} />
          <Route path="privacy/:id" element={<ErasurePage />} />
          <Route path="comparisons" element={<ComparisonsPage />} />
          <Route path="comparisons/:id" element={<ComparisonPage />} />

          <Route path="cost" element={<CostPage />} />
          <Route path="ai-access" element={<AccessPage />} />
          <Route path="residency" element={<ResidencyPage />} />
          <Route path="ai-search" element={<SearchPage />} />
          <Route path="ai-search/models/:id" element={<ModelPage />} />
          <Route path="ai-search/:id" element={<CollectionPage />} />

          <Route path="policies" element={<PoliciesPage />} />
          <Route path="policies/new" element={<CreatePolicyPage />} />
          <Route path="policies/:id" element={<PolicyPage />} />
          <Route path="policies/:id/edit" element={<EditPolicyPage />} />

          <Route path="column-tags" element={<TagsPage />} />
          <Route path="column-tags/:tableRef" element={<TableTagsPage />} />
          <Route path="agents" element={<AgentsPage />} />
          <Route path="evidence" element={<EvidencePage />} />
          <Route path="lineage" element={<LineagePage />} />
          <Route path="lineage/:streamId" element={<LineageTablePage />} />
          <Route path="contracts" element={<ContractsPage />} />
          <Route path="contracts/:streamId" element={<ContractPage />} />

          <Route path="*" element={<Navigate to="/connections" replace />} />
        </Route>
      </Routes>
    </Suspense>
  );
}
