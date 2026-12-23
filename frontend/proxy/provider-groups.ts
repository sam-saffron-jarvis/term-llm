import type {
  ProxyAdminRoute,
  ProxyCaller,
  ProxyMCPServer,
  ProxyProvider,
  ProxyProviderFamily,
  ProxyProviderStatus,
  ProxyState,
} from '../src/api/proxy-client';

export const providerFamilies: [ProxyProviderFamily, string][] = [
  ['inference', 'Inference'],
  ['classification', 'Classification'],
  ['mcp', 'MCP'],
  ['search', 'Search'],
  ['media', 'Media'],
  ['embeddings', 'Embeddings'],
  ['relay', 'Relay'],
];

export interface ProviderGroup extends Omit<ProxyProvider, 'routes'> {
  routes: ProxyAdminRoute[];
  mcp?: ProxyMCPServer;
}

export interface MCPStatusSummary {
  status: ProxyProviderStatus;
  reason: string;
  ready: boolean;
}

export function mcpStatusSummary(server: ProxyMCPServer): MCPStatusSummary {
  if (server.status === 'draft') {
    return { status: 'orange', reason: 'Credentials needed', ready: false };
  }
  const prefix = server.paused ? 'Paused · ' : '';
  if (server.status === 'blocked') {
    const label =
      server.blocked_reason === 'metadata_changed'
        ? 'OAuth metadata changed'
        : server.blocked_reason === 'origin_changed'
          ? 'Public origin changed'
          : 'Registration blocked';
    return { status: 'red', reason: `${prefix}${label}`, ready: false };
  }
  if (server.status === 'repair') {
    return { status: 'red', reason: `${prefix}Repair secret`, ready: false };
  }
  if (server.status === 'reconnect') {
    return { status: 'red', reason: `${prefix}Reconnect needed`, ready: false };
  }
  if (server.status === 'signin') {
    return { status: 'orange', reason: `${prefix}Sign-in needed`, ready: false };
  }
  if (server.paused) {
    return { status: 'orange', reason: 'Paused by admin', ready: false };
  }
  return { status: 'green', reason: '', ready: true };
}

/**
 * A provider's visible name is its ID: it is unique, and it is what appears
 * in URLs and client configs. The label only describes it, because several
 * providers can share a preset's default label (two "Anthropic" accounts).
 */
export function providerName(provider: Pick<ProxyProvider, 'id'>): string {
  return provider.id;
}

/** ID plus a differing label, for tooltips and accessible names. */
export function providerTitle(provider: Pick<ProxyProvider, 'id' | 'label'>): string {
  const label = provider.label?.trim();
  return label && label !== provider.id ? `${provider.id} (${label})` : provider.id;
}

export function providerGroups(state: ProxyState): ProviderGroup[] {
  const routes = new Map(state.routes.map((route) => [route.name, route]));
  const standard: ProviderGroup[] = state.providers.map((provider) => ({
    ...provider,
    routes: provider.routes.flatMap((name) => {
      const route = routes.get(name);
      return route ? [route] : [];
    }),
  }));
  const mcp: ProviderGroup[] = (state.mcp ?? []).map((server) => {
    const summary = mcpStatusSummary(server);
    return {
      id: server.id,
      label: server.label,
      family: 'mcp',
      status: summary.status,
      reason: summary.reason,
      routes: [],
      testable: summary.ready,
      mcp: server,
    };
  });
  return [...standard, ...mcp];
}

export function providerApproval(
  group: ProviderGroup,
  caller: ProxyCaller,
): 'none' | 'partial' | 'approved' {
  if (caller.revoked) return 'none';
  if (group.mcp) {
    return group.mcp.approved.includes(caller.id) ? 'approved' : 'none';
  }
  const count = group.routes.filter((route) => caller.grants.includes(route.name)).length;
  if (!count && !group.routes.some((route) => caller.pending?.includes(route.name))) return 'none';
  return count === group.routes.length ? 'approved' : 'partial';
}
