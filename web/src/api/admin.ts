import { get, post, put, patch, del, setClientTokenType } from './client';
import type {
  ConnectionHistoryPage,
  ConnectionHistoryQuery,
  ConnectionHistoryRow,
  ConnectionHistoryTotal,
  ConnectionLoggingControl,
  Node,
  NodeChain,
  CreateNodeChainRequest,
  CreateNodeChainBatchRequest,
  CreateNodeChainBatchResponse,
  PlanRoutesResponse,
  UpdateNodeChainRequest,
  NodeMetricsEntry,
  GenerateTokenResponse,
  ProvisionNodeRequest,
  NodeEventPage,
  NodeEventFilterOptions,
  NodeEventQuery,
  NodeGroup,
  NodeGroupDetail,
  CreateNodeGroupRequest,
  UpdateNodeGroupRequest,
  Plan,
  ResetTicketGrant,
  UserResetTicket,
  AdminUserOrder,
  OrderReceipt,
  GrantUserPlanRequest,
  GrantResetTicketRequest,
  CreatePlanRequest,
  UpdatePlanRequest,
  User,
  UserDetail,
  UserClientAddresses,
  UserTunnelSessions,
  PaginatedUsers,
  UpdateUserRequest,
  CreateUserRequest,
  CreateUserResponse,
  UpdateNodeRequest,
  ListUsersParams,
  AdminOrderItem,
  AdminOrderAudit,
  DashboardStats,
  OnlineUser,
  UUIDEvictionStatus,
  TerminateSessionResponse,
  LoginRequest,
  LoginResponse,
  TwoFASetup,
  TwoFAEnableRequest,
  TwoFADisableRequest,
  TwoFAStatus,
  AdminSupportTicket,
  AdminSupportTicketList,
  AdminSupportSummary,
  SupportThread,
  SupportMessage,
  SupportStatus,
  SupportPriority,
  SupportCategory,
  SupportCategoryInput,
  SupportFAQ,
  SupportFAQInput,
  Announcement,
  CreateAnnouncementRequest,
  UpdateAnnouncementRequest,
  Setting,
  Inbound,
  CreateInboundRequest,
  TrafficHistoryEntry,
  DashboardAlerts,
  NodeTraffic,
  TrafficWindow,
  UserTraffic,
  LoginHistoryEntry,
  ActivityEntry,
  NodeTLSStatus,
  IssueCertificateRequest,
  XrayVersionResponse,
  UpdateXrayRequest,
  BackupListResponse,
  TriggerBackupResponse,
  PromotionCode,
  PromotionRequest,
  SubscriptionDomain,
  SubscriptionDomainHealth,
  CreateSubscriptionDomainRequest,
  UpdateSubscriptionDomainRequest,
  RoutingProfile,
  RoutingProfileResponse,
  NodeTagCount,
  RuleSetCatalogEntry,
  RuleSetContents,
  AdminAccount,
  AdminDirectoryEntry,
  AdminRole,
} from './types';

function applyAdminClient() {
  setClientTokenType('admin');
}

export function getConnectionLogging(nodeId: string): Promise<ConnectionLoggingControl> {
  applyAdminClient();
  return get<ConnectionLoggingControl>(`/api/v1/admin/nodes/${encodeURIComponent(nodeId)}/connection-logging`);
}

export function setConnectionLogging(nodes: readonly { readonly id: string; readonly expected_revision: string }[], enabled: boolean): Promise<Record<string, { enabled: boolean; revision: string; collection_epoch: string | null }>> {
  applyAdminClient();
  return post('/api/v1/admin/nodes/connection-logging', { nodes, enabled });
}

function historyParams(query: ConnectionHistoryQuery): string {
  const params = new URLSearchParams();
  for (const [key, value] of Object.entries(query)) {
    if (value !== undefined && value !== '') params.set(key, String(value));
  }
  return params.toString();
}

export function getConnectionHistory(kind: 'sessions' | 'flows', query: ConnectionHistoryQuery): Promise<ConnectionHistoryPage> {
  applyAdminClient();
  return get(`/api/v1/admin/connection-history/${kind}?${historyParams(query)}`);
}

export function getConnectionHistoryDetail(kind: 'sessions' | 'flows', row: ConnectionHistoryRow): Promise<ConnectionHistoryRow> {
  applyAdminClient();
  const entity = kind === 'flows' ? row.event.flow_id : row.event.tunnel_id;
  return get(`/api/v1/admin/connection-history/${kind}/${encodeURIComponent(row.node_id)}/${encodeURIComponent(row.event.collection_epoch)}/${encodeURIComponent(entity ?? '')}`);
}

export function getConnectionHistoryAggregate(query: ConnectionHistoryQuery): Promise<ConnectionHistoryTotal[]> {
  applyAdminClient();
  return get(`/api/v1/admin/connection-history/aggregate?${historyParams(query)}`);
}

export function adminLogin(req: LoginRequest): Promise<LoginResponse> {
  applyAdminClient();
  return post<LoginResponse>('/api/v1/admin/auth/login', req);
}

export function admin2FAStatus(): Promise<TwoFAStatus> {
  applyAdminClient();
  return get<TwoFAStatus>('/api/v1/admin/auth/2fa/status');
}

export function admin2FASetup(): Promise<TwoFASetup> {
  applyAdminClient();
  return get<TwoFASetup>('/api/v1/admin/auth/2fa/setup');
}

export function admin2FAEnable(req: TwoFAEnableRequest): Promise<void> {
  applyAdminClient();
  return post<void>('/api/v1/admin/auth/2fa/enable', req);
}

export function admin2FADisable(req: TwoFADisableRequest): Promise<void> {
  applyAdminClient();
  return post<void>('/api/v1/admin/auth/2fa/disable', req);
}

export function listUUIDEvictions(): Promise<UUIDEvictionStatus[]> {
  applyAdminClient();
  return get<UUIDEvictionStatus[]>('/api/v1/admin/uuid-evictions');
}

// Whether the scheduler evicts over-cap online UUID slots (server-side switch).
export function getConcurrencyEnforcement(): Promise<{ enforced: boolean }> {
  applyAdminClient();
  return get<{ enforced: boolean }>('/api/v1/admin/concurrency-enforcement');
}

export function retryUUIDEviction(uuid: string): Promise<{state:string;message:string}> {
  applyAdminClient();
  return post<{state:string;message:string}>(`/api/v1/admin/uuid-evictions/${encodeURIComponent(uuid)}/retry`);
}

export function listNodes(): Promise<Node[]> {
  applyAdminClient();
  return get<Node[]>('/api/v1/admin/nodes');
}

export function getNode(id: string): Promise<Node> {
  applyAdminClient();
  return get<Node>(`/api/v1/admin/nodes/${id}`);
}

/** Atomically sets the node SNI and every enabled Reality listener's target. */
export function setRealityTarget(id: string, hostname: string): Promise<{ reality_client_sni: string }> {
  applyAdminClient();
  return put<{ reality_client_sni: string }>(`/api/v1/admin/nodes/${id}/reality-target`, { hostname });
}

export function getNodeEvents(nodeId: string, query: NodeEventQuery = {}): Promise<NodeEventPage> {
  applyAdminClient();
  const params = new URLSearchParams();
  if (query.eventTypes?.length) params.set('event_type', query.eventTypes.join(','));
  if (query.severities?.length) params.set('severity', query.severities.join(','));
  if (query.hours) params.set('hours', String(query.hours));
  params.set('limit', String(query.limit ?? 25));
  params.set('offset', String(query.offset ?? 0));
  return get<NodeEventPage>(`/api/v1/admin/nodes/${nodeId}/events?${params.toString()}`);
}

export function getNodeEventFilters(): Promise<NodeEventFilterOptions> {
  applyAdminClient();
  return get<NodeEventFilterOptions>('/api/v1/admin/nodes/event-filters');
}

export function getNodeMetrics(id: string, hours = 24): Promise<NodeMetricsEntry[]> {
  applyAdminClient();
  return get<NodeMetricsEntry[]>(`/api/v1/admin/nodes/${id}/metrics?hours=${hours}`);
}

export function deleteNode(id: string): Promise<void> {
  applyAdminClient();
  return del<void>(`/api/v1/admin/nodes/${id}`);
}

export function generateNodeToken(req?: ProvisionNodeRequest): Promise<GenerateTokenResponse> {
  applyAdminClient();
  return post<GenerateTokenResponse>('/api/v1/admin/nodes/token', req);
}

export function listNodeGroups(): Promise<NodeGroup[]> {
  applyAdminClient();
  return get<NodeGroup[]>('/api/v1/admin/node-groups');
}

export function getNodeGroup(id: string): Promise<NodeGroupDetail> {
  applyAdminClient();
  return get<NodeGroupDetail>(`/api/v1/admin/node-groups/${id}`);
}

export function createNodeGroup(req: CreateNodeGroupRequest): Promise<NodeGroup> {
  applyAdminClient();
  return post<NodeGroup>('/api/v1/admin/node-groups', req);
}

export function updateNodeGroup(id: string, req: UpdateNodeGroupRequest): Promise<NodeGroup> {
  applyAdminClient();
  return put<NodeGroup>(`/api/v1/admin/node-groups/${id}`, req);
}

export function deleteNodeGroup(id: string): Promise<void> {
  applyAdminClient();
  return del<void>(`/api/v1/admin/node-groups/${id}`);
}

export function setNodeGroupNodes(id: string, nodeIds: string[]): Promise<void> {
  applyAdminClient();
  return put<void>(`/api/v1/admin/node-groups/${id}/nodes`, { node_ids: nodeIds });
}

export function listNodeChains(): Promise<NodeChain[]> {
  applyAdminClient();
  return get<NodeChain[]>('/api/v1/admin/node-chains');
}

export function createNodeChain(request: CreateNodeChainRequest): Promise<NodeChain> {
  applyAdminClient();
  return post<NodeChain>('/api/v1/admin/node-chains', request);
}

export function createNodeChainBatch(request: CreateNodeChainBatchRequest): Promise<CreateNodeChainBatchResponse> {
  applyAdminClient();
  return post<CreateNodeChainBatchResponse>('/api/v1/admin/node-chains/batch', request);
}

export function getPlanRoutes(id: string): Promise<PlanRoutesResponse> {
  applyAdminClient();
  return get<PlanRoutesResponse>(`/api/v1/admin/plans/${id}/routes`);
}

export function setPlanRoutes(id: string, chainIds: string[]): Promise<PlanRoutesResponse> {
  applyAdminClient();
  return put<PlanRoutesResponse>(`/api/v1/admin/plans/${id}/routes`, { chain_ids: chainIds });
}

export function updateNodeChain(id: string, request: UpdateNodeChainRequest): Promise<NodeChain> {
  applyAdminClient();
  return patch<NodeChain>(`/api/v1/admin/node-chains/${id}`, request);
}

export function deleteNodeChain(id: string): Promise<void> {
  applyAdminClient();
  return del<void>(`/api/v1/admin/node-chains/${id}`);
}

export function setNodeChainGroups(id: string, groupIds: string[]): Promise<void> {
  applyAdminClient();
  return put<void>(`/api/v1/admin/node-chains/${id}/groups`, { group_ids: groupIds });
}

export function listPlans(): Promise<Plan[]> {
  applyAdminClient();
  return get<Plan[]>('/api/v1/admin/plans');
}

export function getPlan(id: string): Promise<Plan> {
  applyAdminClient();
  return get<Plan>(`/api/v1/admin/plans/${id}`);
}

export function createPlan(req: CreatePlanRequest): Promise<Plan> {
  applyAdminClient();
  return post<Plan>('/api/v1/admin/plans', req);
}

export function updatePlan(id: string, req: UpdatePlanRequest): Promise<Plan> {
  applyAdminClient();
  return put<Plan>(`/api/v1/admin/plans/${id}`, req);
}

export function deletePlan(id: string): Promise<void> {
  applyAdminClient();
  return del<void>(`/api/v1/admin/plans/${id}`);
}

export function listPromotions(): Promise<PromotionCode[]> {
  applyAdminClient();
  return get<PromotionCode[]>('/api/v1/admin/promotions');
}

export function listUserOrders(userId: string): Promise<AdminUserOrder[]> {
  applyAdminClient();
  return get<AdminUserOrder[]>(`/api/v1/admin/users/${userId}/orders`);
}

export function getUserOrderReceipt(userId: string, orderId: string): Promise<OrderReceipt> {
  applyAdminClient();
  return get<OrderReceipt>(`/api/v1/admin/users/${userId}/orders/${orderId}/receipt`);
}

export function grantUserPlan(userId: string, req: GrantUserPlanRequest): Promise<AdminUserOrder> {
  applyAdminClient();
  return post<AdminUserOrder>(`/api/v1/admin/users/${userId}/plan-grants`, req);
}

export function listUserResetTickets(userId: string): Promise<UserResetTicket[]> {
  applyAdminClient();
  return get<UserResetTicket[]>(`/api/v1/admin/users/${userId}/reset-tickets`);
}

export function revokeUserResetTicket(userId: string, ticketId: string): Promise<void> {
  applyAdminClient();
  return del<void>(`/api/v1/admin/users/${userId}/reset-tickets/${ticketId}`);
}

export function listResetTicketGrants(): Promise<ResetTicketGrant[]> {
  applyAdminClient();
  return get<ResetTicketGrant[]>('/api/v1/admin/reset-tickets');
}

export function grantResetTickets(req: GrantResetTicketRequest): Promise<ResetTicketGrant> {
  applyAdminClient();
  return post<ResetTicketGrant>('/api/v1/admin/reset-tickets', req);
}

export function createPromotion(req: PromotionRequest): Promise<PromotionCode> {
  applyAdminClient();
  return post<PromotionCode>('/api/v1/admin/promotions', req);
}

export function updatePromotion(id: string, req: PromotionRequest): Promise<PromotionCode> {
  applyAdminClient();
  return put<PromotionCode>(`/api/v1/admin/promotions/${id}`, req);
}

export function deletePromotion(id: string): Promise<{ message: string }> {
  applyAdminClient();
  return del<{ message: string }>(`/api/v1/admin/promotions/${id}`);
}

export function listUsers(params?: ListUsersParams): Promise<PaginatedUsers> {
  applyAdminClient();
  const searchParams = new URLSearchParams();
  if (params?.page) searchParams.set('page', String(params.page));
  if (params?.limit) searchParams.set('limit', String(params.limit));
  if (params?.search) searchParams.set('search', params.search);
  if (params?.status) searchParams.set('status', params.status);
  const query = searchParams.toString();
  return get<PaginatedUsers>(`/api/v1/admin/users${query ? `?${query}` : ''}`);
}

export function getUser(id: string): Promise<UserDetail> {
  applyAdminClient();
  return get<UserDetail>(`/api/v1/admin/users/${id}`);
}

export function getUserClientAddresses(id: string): Promise<UserClientAddresses> {
  applyAdminClient();
  return get<UserClientAddresses>(`/api/v1/admin/users/${id}/client-addresses`);
}

export function getUserTunnelSessions(id: string): Promise<UserTunnelSessions> {
  applyAdminClient();
  return get<UserTunnelSessions>(`/api/v1/admin/users/${id}/tunnel-sessions`);
}

export function updateUser(id: string, req: UpdateUserRequest): Promise<User> {
  applyAdminClient();
  return put<User>(`/api/v1/admin/users/${id}`, req);
}

export function deleteUser(id: string): Promise<void> {
  applyAdminClient();
  return del<void>(`/api/v1/admin/users/${id}`);
}

export function getUserTraffic(id: string, window: TrafficWindow = 'month'): Promise<UserTraffic> {
  applyAdminClient();
  return get<UserTraffic>(`/api/v1/admin/users/${id}/traffic?window=${window}`);
}

export function getUserLoginHistory(id: string, limit = 50): Promise<LoginHistoryEntry[]> {
  applyAdminClient();
  return get<LoginHistoryEntry[]>(`/api/v1/admin/users/${id}/login-history?limit=${limit}`);
}

export function adminListOrders(status?: string): Promise<AdminOrderItem[]> {
  applyAdminClient();
  const query = status ? `?status=${encodeURIComponent(status)}` : '';
  return get<AdminOrderItem[]>(`/api/v1/admin/orders${query}`);
}

export function adminMarkOrderPaid(id: string): Promise<AdminOrderItem> {
  applyAdminClient();
  return post<AdminOrderItem>(`/api/v1/admin/orders/${id}/pay`);
}

export function adminCancelOrder(id: string): Promise<void> {
  applyAdminClient();
  return post<void>(`/api/v1/admin/orders/${id}/cancel`);
}

export function getOrderAudit(id: string): Promise<AdminOrderAudit> {
  applyAdminClient();
  return get<AdminOrderAudit>(`/api/v1/admin/orders/${encodeURIComponent(id)}/audit`);
}

export function getDashboardStats(): Promise<DashboardStats> {
  applyAdminClient();
  return get<DashboardStats>('/api/v1/admin/stats');
}

export function getOnlineUsers(): Promise<OnlineUser[]> {
  applyAdminClient();
  return get<OnlineUser[]>('/api/v1/admin/online-users');
}

export function terminateSession(
  deviceId: string,
  cooldownMinutes?: number,
): Promise<TerminateSessionResponse> {
  applyAdminClient();
  return post<TerminateSessionResponse>(`/api/v1/admin/devices/${deviceId}/terminate`, {
    cooldown_minutes: cooldownMinutes ?? 0,
  });
}

export function getTrafficHistory(): Promise<TrafficHistoryEntry[]> {
  applyAdminClient();
  return get<TrafficHistoryEntry[]>('/api/v1/admin/stats/traffic-history');
}

export function getDashboardAlerts(): Promise<DashboardAlerts> {
  applyAdminClient();
  return get<DashboardAlerts>('/api/v1/admin/stats/alerts');
}

export function acknowledgeAlert(alertId: string, ack: boolean): Promise<void> {
  applyAdminClient();
  return patch<void>(`/api/v1/admin/alerts/${alertId}`, { ack });
}

// One request, because the endpoint accepts both fields and two calls would leave
// the alert acknowledged but un-silenced if the second failed.
export function acknowledgeAndSilenceAlert(alertId: string, minutes: number): Promise<void> {
  applyAdminClient();
  return patch<void>(`/api/v1/admin/alerts/${alertId}`, { ack: true, silence_minutes: minutes });
}

export function silenceAlert(alertId: string, minutes: number): Promise<void> {
  applyAdminClient();
  return patch<void>(`/api/v1/admin/alerts/${alertId}`, { silence_minutes: minutes });
}

// Resolves an alert the evaluator cannot resolve itself. The server refuses this
// with 409 for anything still being measured, so callers should only offer it on
// a stale alert or one whose node is gone.
export function closeAlert(alertId: string): Promise<void> {
  applyAdminClient();
  return patch<void>(`/api/v1/admin/alerts/${alertId}`, { close: true });
}

export function getNodeTraffic(window: TrafficWindow = 'today', limit = 10): Promise<NodeTraffic[]> {
  applyAdminClient();
  const params = new URLSearchParams({ window, limit: String(limit) });
  return get<NodeTraffic[]>(`/api/v1/admin/stats/node-traffic?${params.toString()}`);
}

export interface ActivityTarget {
  type: string;
  id: string;
}

export function getActivity(limit = 20, target?: ActivityTarget): Promise<ActivityEntry[]> {
  applyAdminClient();
  const params = new URLSearchParams({ limit: String(limit) });
  if (target) {
    params.set('target_type', target.type);
    params.set('target_id', target.id);
  }
  return get<ActivityEntry[]>(`/api/v1/admin/activity?${params.toString()}`);
}

export function listAnnouncements(): Promise<Announcement[]> {
  applyAdminClient();
  return get<Announcement[]>('/api/v1/admin/announcements');
}

export function createAnnouncement(req: CreateAnnouncementRequest): Promise<Announcement> {
  applyAdminClient();
  return post<Announcement>('/api/v1/admin/announcements', req);
}

export function updateAnnouncement(id: string, req: UpdateAnnouncementRequest): Promise<Announcement> {
  applyAdminClient();
  return put<Announcement>(`/api/v1/admin/announcements/${id}`, req);
}

export function previewAnnouncement(format: string, content: string): Promise<{ html: string }> {
  applyAdminClient();
  return post<{ html: string }>('/api/v1/admin/announcements/preview', { format, content });
}

export function deleteAnnouncement(id: string): Promise<void> {
  applyAdminClient();
  return del<void>(`/api/v1/admin/announcements/${id}`);
}

export function uploadAnnouncementImage(file: File): Promise<{ url: string }> {
  applyAdminClient();
  const formData = new FormData();
  formData.append('image', file);
  return post<{ url: string }>('/api/v1/admin/uploads/image', formData);
}

export function getSettings(): Promise<Setting[]> {
  applyAdminClient();
  return get<Setting[]>('/api/v1/admin/settings');
}

export function updateSettings(settings: Record<string, unknown>): Promise<void> {
  applyAdminClient();
  return put<void>('/api/v1/admin/settings', settings);
}

export function listInbounds(nodeId: string): Promise<Inbound[]> {
  applyAdminClient();
  return get<Inbound[]>(`/api/v1/admin/nodes/${nodeId}/inbounds`);
}

export function createInbound(nodeId: string, req: CreateInboundRequest): Promise<Inbound> {
  applyAdminClient();
  return post<Inbound>(`/api/v1/admin/nodes/${nodeId}/inbounds`, req);
}

export function toggleInbound(id: string): Promise<Inbound> {
  applyAdminClient();
  return put<Inbound>(`/api/v1/admin/inbounds/${id}/toggle`);
}

export function deleteInbound(id: string): Promise<void> {
  applyAdminClient();
  return del<void>(`/api/v1/admin/inbounds/${id}`);
}

export function getNodeTLSStatus(nodeId: string): Promise<NodeTLSStatus> {
  applyAdminClient();
  return get<NodeTLSStatus>(`/api/v1/admin/nodes/${nodeId}/tls`);
}

export function issueNodeCertificate(nodeId: string, req: IssueCertificateRequest): Promise<void> {
  applyAdminClient();
  return post<void>(`/api/v1/admin/nodes/${nodeId}/tls/issue`, req);
}

export function getNodeXrayVersion(nodeId: string): Promise<XrayVersionResponse> {
  applyAdminClient();
  return get<XrayVersionResponse>(`/api/v1/admin/nodes/${nodeId}/xray`);
}

export function updateNodeXray(nodeId: string, req: UpdateXrayRequest): Promise<void> {
  applyAdminClient();
  return post<void>(`/api/v1/admin/nodes/${nodeId}/xray/update`, req);
}

export function createUser(req: CreateUserRequest): Promise<CreateUserResponse> {
  applyAdminClient();
  return post<CreateUserResponse>('/api/v1/admin/users', req);
}

export function resetUserTraffic(id: string): Promise<void> {
  applyAdminClient();
  return post<void>(`/api/v1/admin/users/${id}/reset-traffic`);
}

export function updateNode(id: string, req: UpdateNodeRequest): Promise<Node> {
  applyAdminClient();
  return put<Node>(`/api/v1/admin/nodes/${id}`, req);
}

export interface ConnectionCheck {
  step: string;
  ok: boolean;
  detail?: string;
}

export interface ConnectionResult {
  ok: boolean;
  checks: ConnectionCheck[];
  elapsed_ms: number;
}

export function testS3Connection(input: Record<string, string>): Promise<ConnectionResult> {
  applyAdminClient();
  return post<ConnectionResult>('/api/v1/admin/settings/test/s3', input);
}

export function testTelegramConnection(input: Record<string, string>): Promise<ConnectionResult> {
  applyAdminClient();
  return post<ConnectionResult>('/api/v1/admin/settings/test/telegram', input);
}

export function triggerBackup(): Promise<TriggerBackupResponse> {
  applyAdminClient();
  return post<TriggerBackupResponse>('/api/v1/admin/backup/trigger');
}

export function listBackups(): Promise<BackupListResponse> {
  applyAdminClient();
  return get<BackupListResponse>('/api/v1/admin/backup/list');
}

export function getBackupDownloadUrl(key?: string): string {
  applyAdminClient();
  const base = '/api/v1/admin/backup/download';
  return key ? `${base}?key=${encodeURIComponent(key)}` : base;
}

export function listSubscriptionDomains(): Promise<SubscriptionDomain[]> {
  applyAdminClient();
  return get<SubscriptionDomain[]>('/api/v1/admin/subscription-domains');
}

export function createSubscriptionDomain(req: CreateSubscriptionDomainRequest): Promise<SubscriptionDomain> {
  applyAdminClient();
  return post<SubscriptionDomain>('/api/v1/admin/subscription-domains', req);
}

export function updateSubscriptionDomain(
  id: string,
  req: UpdateSubscriptionDomainRequest,
): Promise<SubscriptionDomain> {
  applyAdminClient();
  return put<SubscriptionDomain>(`/api/v1/admin/subscription-domains/${encodeURIComponent(id)}`, req);
}

export function deleteSubscriptionDomain(id: string): Promise<void> {
  applyAdminClient();
  return del<void>(`/api/v1/admin/subscription-domains/${encodeURIComponent(id)}`);
}

export function getSubscriptionDomainHealth(): Promise<SubscriptionDomainHealth[]> {
  applyAdminClient();
  return get<SubscriptionDomainHealth[]>('/api/v1/admin/subscription-domains/health');
}

export function getRoutingProfile(): Promise<RoutingProfileResponse> {
  applyAdminClient();
  return get<RoutingProfileResponse>('/api/v1/admin/routing-profile');
}

export function saveRoutingProfile(profile: RoutingProfile): Promise<RoutingProfileResponse> {
  applyAdminClient();
  return put<RoutingProfileResponse>('/api/v1/admin/routing-profile', profile);
}

export function resetRoutingProfile(): Promise<RoutingProfileResponse> {
  applyAdminClient();
  return del<RoutingProfileResponse>('/api/v1/admin/routing-profile');
}

export function previewRoutingProfile(profile: RoutingProfile): Promise<{ yaml: string }> {
  applyAdminClient();
  return post<{ yaml: string }>('/api/v1/admin/routing-profile/preview', profile);
}

export function listNodeTags(): Promise<NodeTagCount[]> {
  applyAdminClient();
  return get<NodeTagCount[]>('/api/v1/admin/node-tags');
}

export function getRuleSetCatalog(): Promise<RuleSetCatalogEntry[]> {
  applyAdminClient();
  return get<RuleSetCatalogEntry[]>('/api/v1/admin/rule-sets/catalog');
}

export function getRuleSetContents(url: string, format?: string): Promise<RuleSetContents> {
  applyAdminClient();
  const q = new URLSearchParams({ url });
  if (format) q.set('format', format);
  return get<RuleSetContents>(`/api/v1/admin/rule-sets/contents?${q.toString()}`);
}

export function decodeRuleSetFile(file: File): Promise<RuleSetContents> {
  applyAdminClient();
  const form = new FormData();
  form.append('file', file);
  return post<RuleSetContents>('/api/v1/admin/rule-sets/decode', form);
}

export function getSupportSummary(): Promise<AdminSupportSummary> {
  applyAdminClient();
  return get<AdminSupportSummary>('/api/v1/admin/support/summary');
}

export type SupportAssigneeFilter = 'all' | 'mine' | 'unassigned';

export function listSupportTickets(params: { status?: SupportStatus | ''; assignee?: SupportAssigneeFilter; q?: string; page?: number; limit?: number }): Promise<AdminSupportTicketList> {
  applyAdminClient();
  const query = new URLSearchParams();
  if (params.status) query.set('status', params.status);
  if (params.assignee && params.assignee !== 'all') query.set('assignee', params.assignee);
  if (params.q?.trim()) query.set('q', params.q.trim());
  query.set('page', String(params.page ?? 1));
  query.set('limit', String(params.limit ?? 20));
  return get<AdminSupportTicketList>(`/api/v1/admin/support/tickets?${query.toString()}`);
}

export function getSupportTicket(id: string): Promise<SupportThread<AdminSupportTicket>> {
  applyAdminClient();
  return get<SupportThread<AdminSupportTicket>>(`/api/v1/admin/support/tickets/${id}`);
}

export function replySupportTicket(id: string, body: string, notifyUser: boolean): Promise<SupportMessage> {
  applyAdminClient();
  return post<SupportMessage>(`/api/v1/admin/support/tickets/${id}/messages`, { body, notify_user: notifyUser });
}

export function updateSupportTicket(id: string, req: { status?: SupportStatus; priority?: SupportPriority; assigned_admin_id?: string }): Promise<void> {
  applyAdminClient();
  return patch<void>(`/api/v1/admin/support/tickets/${id}`, req);
}

export function deleteSupportTicket(id: string): Promise<void> {
  applyAdminClient();
  return del<void>(`/api/v1/admin/support/tickets/${id}`);
}

export function listSupportCategories(): Promise<SupportCategory[]> {
  applyAdminClient();
  return get<SupportCategory[]>('/api/v1/admin/support/categories');
}

export function createSupportCategory(req: SupportCategoryInput): Promise<SupportCategory> {
  applyAdminClient();
  return post<SupportCategory>('/api/v1/admin/support/categories', req);
}

export function updateSupportCategory(id: string, req: SupportCategoryInput): Promise<void> {
  applyAdminClient();
  return put<void>(`/api/v1/admin/support/categories/${id}`, req);
}

export function deleteSupportCategory(id: string): Promise<void> {
  applyAdminClient();
  return del<void>(`/api/v1/admin/support/categories/${id}`);
}

export function listSupportFAQs(): Promise<SupportFAQ[]> {
  applyAdminClient();
  return get<SupportFAQ[]>('/api/v1/admin/support/faqs');
}

export function createSupportFAQ(req: SupportFAQInput): Promise<SupportFAQ> {
  applyAdminClient();
  return post<SupportFAQ>('/api/v1/admin/support/faqs', req);
}

export function updateSupportFAQ(id: string, req: SupportFAQInput): Promise<void> {
  applyAdminClient();
  return put<void>(`/api/v1/admin/support/faqs/${id}`, req);
}

export function deleteSupportFAQ(id: string): Promise<void> {
  applyAdminClient();
  return del<void>(`/api/v1/admin/support/faqs/${id}`);
}

export function listAdmins(): Promise<{ admins: AdminAccount[] }> {
  applyAdminClient();
  return get<{ admins: AdminAccount[] }>('/api/v1/admin/admins');
}

export function listAdminDirectory(): Promise<{ admins: AdminDirectoryEntry[]; me: string }> {
  applyAdminClient();
  return get<{ admins: AdminDirectoryEntry[]; me: string }>('/api/v1/admin/admins/directory');
}

export function createAdmin(req: { email: string; name: string; role: AdminRole; password?: string }): Promise<{ admin: AdminAccount; temporary_password?: string }> {
  applyAdminClient();
  return post<{ admin: AdminAccount; temporary_password?: string }>('/api/v1/admin/admins', req);
}

export function updateAdmin(id: string, req: { name?: string; role?: AdminRole; is_active?: boolean }): Promise<{ admin: AdminAccount }> {
  applyAdminClient();
  return patch<{ admin: AdminAccount }>(`/api/v1/admin/admins/${id}`, req);
}

export function resetAdminPassword(id: string): Promise<{ temporary_password: string }> {
  applyAdminClient();
  return post<{ temporary_password: string }>(`/api/v1/admin/admins/${id}/password`, {});
}

export function deleteAdmin(id: string): Promise<void> {
  applyAdminClient();
  return del<void>(`/api/v1/admin/admins/${id}`);
}

export function getAdminMe(): Promise<{ admin: AdminAccount }> {
  applyAdminClient();
  return get<{ admin: AdminAccount }>('/api/v1/admin/me');
}

export function updateAdminMe(name: string): Promise<{ admin: AdminAccount }> {
  applyAdminClient();
  return patch<{ admin: AdminAccount }>('/api/v1/admin/me', { name });
}

export function changeAdminPassword(currentPassword: string, newPassword: string): Promise<{ token: string }> {
  applyAdminClient();
  return post<{ token: string }>('/api/v1/admin/me/password', { current_password: currentPassword, new_password: newPassword });
}
