import type { AuditRecord, Cluster, Info, Me, Profile, Token } from '../api/types';

export type MockRole = 'admin' | 'developer' | 'viewer';

const ALL = ['audit:read', 'clusters:admin', 'clusters:create', 'clusters:delete', 'clusters:read', 'clusters:update', 'kubeconfig:read', 'tokens:admin', 'tokens:read', 'tokens:write'];
const PERMISSIONS: Record<MockRole, string[]> = {
  admin: ALL,
  developer: ['clusters:create', 'clusters:delete', 'clusters:read', 'clusters:update', 'kubeconfig:read', 'tokens:read', 'tokens:write'],
  viewer: ['clusters:read', 'tokens:read', 'tokens:write'],
};
const DESCRIPTIONS: Record<string, string> = {
  'clusters:read': 'Read your own virtual clusters',
  'clusters:create': 'Create virtual clusters',
  'clusters:update': 'Extend virtual clusters',
  'clusters:delete': 'Delete virtual clusters',
  'kubeconfig:read': 'Download the kubeconfig of your own cluster',
  'clusters:admin': 'Read, change and delete the clusters of every owner',
  'tokens:read': 'Read tokens',
  'tokens:write': 'Create and revoke tokens',
  'tokens:admin': 'Read and revoke the tokens of every owner',
  'audit:read': 'Read the audit log',
};
export const NAMES: Record<MockRole, string> = { admin: 'alex@example.com', developer: 'dana@example.com', viewer: 'vic@example.com' };

export function meFor(role: MockRole): Me {
  return { kind: 'user', name: NAMES[role], authMethod: 'session', owner: NAMES[role], ownerSupported: true, roles: [role], permissions: { global: PERMISSIONS[role], scopes: {}, allScopes: [] } };
}

export function infoFor(role: MockRole): Info {
  return {
    version: '0.1.0',
    features: { oidc: true, mcp: true, kubeconfig: { temporary: true, signin: false } },
    kubernetesVersions: ['1.37'],
    mcpUrl: 'https://console.example.com/mcp',
    tokens: {
      prefix: 'fc_',
      maxDays: 90,
      defaultDays: 30,
      permissions: PERMISSIONS[role].map((name) => ({
        name,
        description: DESCRIPTIONS[name] ?? name,
        default: !['audit:read', 'clusters:admin', 'tokens:admin', 'kubeconfig:read', 'tokens:write'].includes(name),
      })),
    },
  };
}

export const PROFILES: Profile[] = [
  { name: 'small', description: 'One developer, short experiments', budget: { cpu: '2', memory: '4Gi', storage: '10Gi', ephemeralStorage: '20Gi', pods: 30 }, maxTtl: '7d', defaultTtl: '1d', versions: ['1.37'], podSecurity: 'baseline', storageClasses: [{ name: 'standard', default: true }], volumes: 'Delete' },
  { name: 'large', description: 'Integration environments', budget: { cpu: '8', memory: '16Gi', storage: '50Gi', ephemeralStorage: '40Gi', pods: 100 }, maxTtl: '30d', defaultTtl: '7d', versions: ['1.37'], podSecurity: 'restricted', storageClasses: [{ name: 'standard', default: true }], volumes: 'Retain' },
];

export const LIMITS = { clusters: 3, cpu: 12, memoryGi: 24, storageGi: 80 };

const HOUR = 3_600_000;
const iso = (offset: number) => new Date(Date.now() + offset).toISOString();

export type StoredCluster = Omit<Cluster, 'actions' | 'own'> & { readyAt?: number; goneAt?: number };

export function makeCluster(name: string, owner: string, profile: Profile, ttl: string, ttlHours: number, createdAgo = 0): StoredCluster {
  return {
    name,
    owner,
    profile: profile.name,
    kubernetesVersion: profile.versions[0] ?? null,
    budget: profile.budget,
    used: null,
    podSecurity: profile.podSecurity,
    phase: 'Provisioning',
    deleting: false,
    endpoint: null,
    createdAt: iso(-createdAgo),
    ttl,
    expiresAt: iso(ttlHours * HOUR - createdAgo),
    maxTtl: profile.maxTtl,
    volumes: profile.volumes,
    conditions: [{ type: 'Ready', status: 'False', reason: 'Provisioning', message: 'The control plane is starting', lastTransitionTime: iso(-createdAgo) }],
  };
}

export function ready(c: StoredCluster): StoredCluster {
  return {
    ...c,
    phase: 'Ready',
    endpoint: `https://${c.name}.clusters.example.com:6443`,
    used: { cpu: '750m', memory: '1536Mi', storage: '2Gi', ephemeralStorage: '1Gi', pods: '9' },
    conditions: [
      { type: 'Ready', status: 'True', reason: 'Ready', message: 'The cluster is ready', lastTransitionTime: iso(0) },
      { type: 'ControlPlaneReady', status: 'True', reason: 'Running', message: 'The API server answers', lastTransitionTime: iso(0) },
      { type: 'QuotaApplied', status: 'True', reason: 'Applied', message: 'The budget is enforced', lastTransitionTime: iso(0) },
    ],
  };
}

export function initialClusters(): StoredCluster[] {
  const [small, large] = PROFILES as [Profile, Profile];
  const blocked: StoredCluster = {
    ...makeCluster('payments-integration-environment-eu', 'sam@example.com', large, '14d', 336, 26 * HOUR),
    phase: 'Blocked',
    conditions: [{ type: 'Ready', status: 'False', reason: 'QuotaExceeded', message: 'The host cluster has no room for the control plane. <b>Text stays text.</b>', lastTransitionTime: iso(-HOUR) }],
  };
  return [ready(makeCluster('demo', NAMES.admin, small, '1d', 24, 3 * HOUR)), blocked];
}

export function initialTokens(): Token[] {
  return [
    { id: '00000000-0000-4000-8000-000000000001', name: 'ci pipeline', owner: NAMES.admin, permissions: ['clusters:create', 'clusters:read'], description: 'Preview environments', createdAt: iso(-200 * HOUR), expiresAt: iso(500 * HOUR), lastUsedAt: iso(-2 * HOUR), revokedAt: null, status: 'active' },
    { id: '00000000-0000-4000-8000-000000000002', name: 'old laptop', owner: 'sam@example.com', permissions: ['clusters:read'], description: null, createdAt: iso(-900 * HOUR), expiresAt: iso(-100 * HOUR), lastUsedAt: null, revokedAt: null, status: 'expired' },
  ];
}

export function initialAudit(): AuditRecord[] {
  const rows: [string, string, string | null][] = [
    ['auth.login', NAMES.admin, null],
    ['cluster.create', NAMES.admin, 'demo'],
    ['cluster.create', 'sam@example.com', 'payments-integration-environment-eu'],
    ['kubeconfig.download', NAMES.admin, 'demo'],
    ['token.create', NAMES.admin, null],
    ['cluster.create.denied', NAMES.viewer, 'nope'],
  ];
  return rows
    .map(([action, principal, cluster], i) => ({
      id: i + 1,
      at: iso(-(rows.length - i) * HOUR),
      principal,
      principalKind: 'user',
      roles: principal === NAMES.viewer ? 'viewer' : 'admin',
      action,
      cluster,
      detail: { auth: 'browser', channel: 'rest', clientAddress: '203.0.113.9' },
    }))
    .reverse();
}
