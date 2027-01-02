import type { AuditRecord, Cluster, Condition, Info, Me, Profile, ReservedName, Robot, Token, Totals } from '../api/types';

const APP_DOMAIN = 'apps.example.com';

export type MockRole = 'admin' | 'developer' | 'viewer' | 'lead' | 'auditor';

const ALL = ['audit:read', 'clusters:admin', 'clusters:create', 'clusters:delete', 'clusters:read', 'clusters:update', 'clusters:connect', 'tokens:admin', 'tokens:read', 'tokens:write', 'usage:read'];
const DEVELOPER = ['clusters:create', 'clusters:delete', 'clusters:read', 'clusters:update', 'clusters:connect', 'tokens:read', 'tokens:write'];
const LEAD = ['clusters:delete', 'clusters:read', 'clusters:update', 'teams:lead', 'usage:read'];
const PERMISSIONS: Record<MockRole, string[]> = {
  admin: ALL,
  developer: DEVELOPER,
  lead: DEVELOPER,
  auditor: ['clusters:read', 'usage:read'],
  viewer: ['clusters:read', 'tokens:read', 'tokens:write'],
};
const DESCRIPTIONS: Record<string, string> = {
  'clusters:read': 'Read your own virtual clusters and those of your team',
  'clusters:create': 'Create virtual clusters',
  'clusters:update': 'Keep virtual clusters, and hand your own over to its team',
  'clusters:delete': 'Delete virtual clusters',
  'clusters:connect': 'Connect to your own clusters and to those of your team',
  'clusters:admin': 'Read, change and delete the clusters of every owner, change owners and manage robots',
  'tokens:read': 'Read tokens',
  'tokens:write': 'Create and revoke tokens',
  'tokens:admin': 'Read and revoke the tokens of every owner and end their sessions',
  'audit:read': 'Read the audit log',
  'usage:read': 'Read the usage of every person and team',
};
export const NAMES: Record<MockRole, string> = { admin: 'alex@example.com', developer: 'dana@example.com', viewer: 'vic@example.com', lead: 'lea@example.com', auditor: 'aud@example.com' };
export const SCOPES: Record<MockRole, Record<string, string[]>> = {
  admin: {},
  developer: { payments: DEVELOPER },
  viewer: {},
  auditor: {},
  lead: { payments: [...new Set([...DEVELOPER, ...LEAD])] },
};

const GROUPS: Record<MockRole, string[]> = {
  admin: ['staff', 'platform-admins'],
  developer: ['staff', 'payments-developers'],
  viewer: ['staff'],
  auditor: ['staff', 'platform-auditors'],
  lead: ['staff', 'payments-developers', 'payments-leads'],
};
const TEAM_ROLES: Record<MockRole, Record<string, string[]>> = { admin: {}, developer: { payments: ['developer'] }, viewer: {}, auditor: {}, lead: { payments: ['developer', 'lead'] } };

export function meFor(role: MockRole): Me {
  return { kind: 'user', name: NAMES[role], authMethod: 'session', owner: NAMES[role], robot: null, ownerSupported: true, roles: [role], groups: GROUPS[role], globalRoles: [role === 'lead' ? 'developer' : role], teamRoles: TEAM_ROLES[role], permissions: { global: PERMISSIONS[role], scopes: SCOPES[role], allScopes: [] }, localAccount: false };
}

export const SUPPORT = { text: 'Platform team, chat channel #platform', url: 'https://help.example.com/fastcluster' };

export function infoFor(role: MockRole): Info {
  return {
    version: '0.1.2',
    support: SUPPORT,
    features: { oidc: true, mcp: true, local: true },
    kubernetesVersions: ['1.37'],
    mcpUrl: 'https://console.example.com/mcp',
    lifetimeHourMinutes: 60,
    tokens: {
      prefix: 'fc_',
      maxDays: 90,
      defaultDays: 30,
      permissions: PERMISSIONS[role].filter((name) => !['audit:read', 'clusters:admin', 'tokens:admin', 'teams:lead', 'usage:read'].includes(name)).map((name) => ({
        name,
        description: DESCRIPTIONS[name] ?? name,
        default: !['clusters:connect', 'tokens:write'].includes(name),
      })),
    },
  };
}

export const ROBOT_PERMISSIONS = ['clusters:connect', 'clusters:create', 'clusters:delete', 'clusters:read', 'clusters:update'].map((name) => ({ name, description: DESCRIPTIONS[name] ?? name, default: name !== 'clusters:connect' }));

export const PROFILES: Profile[] = [
  { name: 'small', description: 'One developer, short experiments', budget: { cpu: '2', memory: '4Gi', storage: '10Gi', ephemeralStorage: '20Gi', pods: 30 }, maxAge: '7d', idleTimeout: '1d', versions: ['1.37'], podSecurity: 'baseline', storageClasses: [{ name: 'standard', default: true }], volumes: 'Delete', egress: { internet: true, allow: [] }, routing: { gateway: 'Shared' } },
  { name: 'large', description: 'Integration environments', budget: { cpu: '8', memory: '16Gi', storage: '50Gi', ephemeralStorage: '40Gi', pods: 100 }, maxAge: '30d', idleTimeout: null, versions: ['1.37'], podSecurity: 'restricted', storageClasses: [{ name: 'standard', default: true }], volumes: 'Delete', egress: { internet: false, allow: [{ cidr: '198.51.100.0/24', ports: [{ protocol: 'TCP', port: 5432 }, { protocol: 'UDP', port: 8000, endPort: 8099 }] }, { cidr: '2001:db8:85a3::/48', ports: [] }] }, routing: { gateway: 'None' } },
];

export const LIMITS: Totals = { clusters: 3, cpu: '12', memory: '24Gi', storage: '80Gi' };
export const TEAMS: Record<string, { limit: Totals; configured: boolean }> = {
  payments: { limit: { clusters: 6, cpu: '20', memory: '40Gi', storage: '80Gi' }, configured: true },
  search: { limit: { clusters: 10, cpu: '20', memory: '40Gi', storage: '100Gi' }, configured: false },
};

const HOUR = 3_600_000;
const iso = (offset: number) => new Date(Date.now() + offset).toISOString();

export type StoredCluster = Omit<Cluster, 'actions' | 'own' | 'health'> & { readyAt?: number; goneAt?: number; idleDays?: number };

/** A condition with a reason that the operator writes. */
export const condition = (type: string, status: Condition['status'], reason: string, message = '', at = iso(0)): Condition => ({ type, status, reason, message, lastTransitionTime: at });

export function makeCluster(name: string, owner: string, profile: Profile, ageHours: number, createdAgo = 0, team: string | null = null): StoredCluster {
  return {
    name,
    owner,
    ownerKind: 'User',
    team,
    profile: profile.name,
    kubernetesVersion: profile.versions[0] ?? null,
    budget: profile.budget,
    used: null,
    podSecurity: profile.podSecurity,
    phase: 'Provisioning',
    deleting: false,
    endpoint: null,
    createdAt: iso(-createdAgo),
    expiresAt: iso(ageHours * HOUR - createdAgo),
    expiryReason: 'MaxAge',
    expiring: false,
    maxAge: profile.maxAge,
    idleTimeout: profile.idleTimeout,
    lastActivity: null,
    volumes: profile.volumes,
    egress: profile.egress,
    egressApplied: false,
    applications: profile.routing.gateway === 'Shared' ? { hostnames: [], count: 0, domain: APP_DOMAIN } : null,
    refused: [],
    conditions: [condition('Ready', 'False', 'ControlPlaneNotReady', 'the control plane is not ready', iso(-createdAgo))],
  };
}

/** Somebody uses the cluster now: an end for idleness moves, at most to the greatest age. */
export function markUsed(c: StoredCluster): void {
  c.lastActivity = iso(0);
  if (!c.idleTimeout || !c.maxAge) return;
  const days = (text: string) => Number.parseInt(text, 10) * 24 * HOUR;
  const oldest = Date.parse(c.createdAt ?? c.lastActivity) + days(c.maxAge);
  const idle = Date.now() + days(c.idleTimeout);
  c.expiresAt = new Date(Math.min(oldest, idle)).toISOString();
  c.expiryReason = idle < oldest ? 'Idle' : 'MaxAge';
  c.expiring = false;
  c.conditions = c.conditions.filter((x) => x.type !== 'Expiring');
}

export function ready(c: StoredCluster, at = iso(0)): StoredCluster {
  return {
    ...c,
    phase: 'Ready',
    egressApplied: true,
    endpoint: `https://${c.name}.clusters.example.com:6443`,
    used: { cpu: '750m', memory: '1536Mi', storage: '2Gi', ephemeralStorage: '1Gi', pods: '9' },
    conditions: [
      condition('Ready', 'True', 'Available', '', at),
      condition('ControlPlaneReady', 'True', 'Available', '', at),
      condition('QuotaApplied', 'True', 'Applied', '', at),
      condition('EgressApplied', 'True', 'Applied', '', at),
      condition('ControlPlaneCurrent', 'True', 'Current', '', c.createdAt ?? iso(0)),
      ...(c.applications ? [condition('RoutingReady', 'True', 'Available', '', at)] : []),
    ],
  };
}

/** Ready since a minute after its creation. */
const made = (c: StoredCluster) => ready(c, new Date(Date.parse(c.createdAt ?? '') + 70_000).toISOString());

export function initialClusters(): StoredCluster[] {
  const [small, large] = PROFILES as [Profile, Profile];
  const blocked: StoredCluster = {
    ...makeCluster('payments-integration-environment-eu', 'sam@example.com', large, 336, 26 * HOUR, 'payments'),
    phase: 'Blocked',
    volumes: 'Retain',
    conditions: [
      condition('Ready', 'False', 'NamespaceRetained', '', iso(-HOUR)),
      condition('NamespaceConflict', 'True', 'NamespaceRetained', 'the namespace holds volumes of a deleted virtual cluster. <b>Text stays text.</b>', iso(-HOUR)),
    ],
  };
  const idle = { ...made(makeCluster('checkout-tests', NAMES.lead, small, 720, 400 * HOUR, 'payments')), idleDays: 12 };
  idle.used = { cpu: '0', memory: '0', storage: '6Gi', ephemeralStorage: '0', pods: '0' };
  const demo: StoredCluster = { ...made(makeCluster('demo', NAMES.admin, small, 24, 19 * HOUR)), expiryReason: 'Idle', expiring: true };
  demo.applications = { hostnames: ['demo.apps.example.com', 'web--demo.apps.example.com', 'payments-integration-environment-preview--demo.apps.example.com'], count: 23, domain: APP_DOMAIN };
  demo.refused = [
    { kind: 'Pod', field: 'spec.containers[*].ports[*].hostPort', count: 3, advice: 'Remove it. Reach the Pod through a Service, or through an HTTPRoute when the cluster has application addresses.' },
    { kind: 'HTTPRoute', field: 'spec.hostnames[*]', count: 1, advice: 'Give 1 to 16 names. Each is the name of the cluster, or a label, two dashes and that name, directly below the domain for applications.' },
  ];
  demo.conditions.push(condition('Expiring', 'True', 'Idle', 'the virtual cluster is not used', iso(-0.6 * HOUR)));
  return [demo, blocked, idle, made(makeCluster('ranking', 'kim@example.com', small, 168, 30 * HOUR, 'search'))];
}

/** A larger installation, for `?mockScene=fleet`: every state that a person can meet. */
export function fleetClusters(): StoredCluster[] {
  const [small, large] = PROFILES as [Profile, Profile];
  const put = (c: StoredCluster, ...changed: Condition[]) => {
    c.conditions = [...changed, ...c.conditions.filter((x) => !changed.some((n) => n.type === x.type))];
    return c;
  };
  const used = (c: StoredCluster, cpu: string, memory: string, storage: string) => {
    c.used = { cpu, memory, storage, ephemeralStorage: '1Gi', pods: '12' };
    return c;
  };
  return [
    ...initialClusters(),
    put(made(makeCluster('orders-api', NAMES.admin, small, 120, 50 * HOUR, 'payments')), condition('ControlPlaneCurrent', 'False', 'Updating', '', iso(-60_000)), condition('Ready', 'False', 'ControlPlaneNotReady', '', iso(-40_000))),
    used(made(makeCluster('load-test', NAMES.admin, small, 144, 70 * HOUR)), '1900m', '3900Mi', '4Gi'),
    put(used(made(makeCluster('billing-migration', 'ira@example.com', large, 400, 300 * HOUR)), '3', '6Gi', '31Gi'), condition('SyncPaused', 'True', 'DatabaseUnknown', 'the database of the control plane is not the known one', iso(-3 * HOUR))),
    put(used(made(makeCluster('search-index', 'kim@example.com', large, 500, 200 * HOUR, 'search')), '1', '3Gi', '12Gi'), condition('EgressApplied', 'False', 'EntryNotApplied', '198.51.100.0/24 lies inside a range of the host', iso(-20 * HOUR))),
    used(made(makeCluster('relevance-lab', 'noa@example.com', large, 600, 90 * HOUR)), '250m', '1Gi', '5Gi'),
    makeCluster('preview-2087', 'noa@example.com', small, 168, 40_000, 'search'),
  ];
}

/** A team at work, for the pictures of the documentation: `?mockRole=developer&mockScene=docs`. */
export function docsClusters(): StoredCluster[] {
  const [small] = PROFILES as [Profile];
  const put = (name: string, ageHours: number, createdAgo: number, usedAgo: number, used: [string, string, string], rest: Partial<StoredCluster> = {}): StoredCluster => ({
    ...made(makeCluster(name, NAMES.developer, small, ageHours, createdAgo * HOUR, 'payments')),
    used: { cpu: used[0], memory: used[1], storage: used[2], ephemeralStorage: '1Gi', pods: '6' },
    expiryReason: 'Idle',
    lastActivity: iso(-usedAgo * HOUR),
    ...rest,
  });
  return [
    put('demo', 65, 42, 0.4, ['800m', '1Gi', '3Gi'], { applications: { hostnames: ['demo.apps.example.com', 'web--demo.apps.example.com'], count: 2, domain: APP_DOMAIN } }),
    put('notes', 105, 100, 19, ['200m', '256Mi', '1Gi'], { expiring: true }),
    put('shop-ci', 34, 23, 1, ['400m', '512Mi', '0'], { owner: 'ci', ownerKind: 'Robot', expiryReason: 'MaxAge' }),
    put('shop-review', 100, 77, 1, ['1200m', '2560Mi', '4Gi'], { owner: 'payments', ownerKind: 'Team' }),
  ];
}

export function initialNames(): ReservedName[] {
  return [
    { name: 'preview-1042', owner: 'ci', ownerKind: 'Robot', team: 'payments', freeAt: iso(150 * HOUR) },
    { name: 'checkout-load-test-of-the-spring-release', owner: 'sam@example.com', ownerKind: 'User', team: null, freeAt: iso(60 * HOUR) },
    { name: 'old-search', owner: null, ownerKind: null, team: null, freeAt: iso(5 * HOUR) },
  ];
}

export function initialTokens(): Token[] {
  return [
    { id: '00000000-0000-4000-8000-000000000001', name: 'ci pipeline', owner: NAMES.admin, createdBy: NAMES.admin, permissions: ['clusters:create', 'clusters:read'], description: 'Preview environments', createdAt: iso(-200 * HOUR), expiresAt: iso(500 * HOUR), lastUsedAt: iso(-2 * HOUR), revokedAt: null, status: 'active' },
    { id: '00000000-0000-4000-8000-000000000002', name: 'old laptop', owner: 'sam@example.com', createdBy: 'sam@example.com', permissions: ['clusters:read'], description: null, createdAt: iso(-900 * HOUR), expiresAt: iso(-100 * HOUR), lastUsedAt: null, revokedAt: null, status: 'expired' },
  ];
}

export type StoredRobot = Omit<Robot, 'clusters' | 'known' | 'grantable'>;

export function initialRobots(): StoredRobot[] {
  const token: Token = { id: '00000000-0000-4000-8000-000000000101', name: 'main pipeline', owner: 'robot:payments/ci', createdBy: NAMES.lead, permissions: ['clusters:create', 'clusters:delete', 'clusters:read'], description: null, createdAt: iso(-200 * HOUR), expiresAt: iso(500 * HOUR), lastUsedAt: iso(-HOUR), revokedAt: null, status: 'active' };
  return [
    { team: 'payments', name: 'ci', description: 'Preview environments of merge requests', createdBy: NAMES.lead, createdAt: iso(-300 * HOUR), tokens: [token] },
    { team: 'search', name: 'nightly', description: null, createdBy: NAMES.admin, createdAt: iso(-90 * HOUR), tokens: [] },
  ];
}

export function initialAudit(): AuditRecord[] {
  const rows: [string, string, string | null][] = [
    ['auth.login', NAMES.admin, null],
    ['cluster.create', NAMES.admin, 'demo'],
    ['cluster.create', 'sam@example.com', 'payments-integration-environment-eu'],
    ['credential.issue', NAMES.admin, 'demo'],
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
