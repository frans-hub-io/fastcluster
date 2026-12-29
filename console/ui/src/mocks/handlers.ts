import { delay, http, HttpResponse } from 'msw';
import type { Cluster, CreateCluster, CreateToken, Token } from '../api/types';
import { infoFor, initialAudit, initialClusters, initialTokens, LIMITS, makeCluster, meFor, PROFILES, ready, type MockRole, type StoredCluster } from './fixtures';

const API = '/api/v1';
const STATE_KEY = 'fastcluster-mock-state';

export const MOCK_TOKEN_VALUE = 'fc_mock-token-value-0123456789abcdef';
export const MOCK_KUBECONFIG = 'apiVersion: v1\nkind: Config\nclusters:\n- name: demo\n  cluster:\n    server: https://demo.clusters.example.com:6443\nusers: []\n';

interface State {
  role: MockRole;
  signedOut: boolean;
  ssoOff: boolean;
  clusters: StoredCluster[];
  tokens: Token[];
  transitionMs: number;
  audit: ReturnType<typeof initialAudit>;
}

function fresh(): State {
  return { role: 'admin', signedOut: false, ssoOff: false, clusters: initialClusters(), tokens: initialTokens(), transitionMs: 1500, audit: initialAudit() };
}

export let state: State = fresh();
export const calls: { method: string; path: string; body: unknown; csrf: string | null }[] = [];

export function resetMockState(): void {
  state = fresh();
  calls.length = 0;
}

/** Keeps the mock data across page loads in the browser; unused in unit tests. */
export function persistMockState(init: Partial<Pick<State, 'role' | 'signedOut' | 'ssoOff'>>): void {
  const saved = window.sessionStorage.getItem(STATE_KEY);
  if (saved) state = JSON.parse(saved) as State;
  Object.assign(state, init);
  save = () => window.sessionStorage.setItem(STATE_KEY, JSON.stringify(state));
  save();
}
let save: () => void = () => undefined;

function fail(status: number, code: string, message: string, details?: Record<string, unknown>) {
  return HttpResponse.json({ code, message, ...(details ? { details } : {}) }, { status });
}

function settle(): void {
  const now = Date.now();
  state.clusters = state.clusters.filter((c) => !c.goneAt || c.goneAt > now).map((c) => (c.readyAt && c.readyAt <= now && !c.deleting ? { ...ready(c), readyAt: undefined } : c));
  save();
}

const admin = () => state.role === 'admin';
const me = () => meFor(state.role);
const visible = () => state.clusters.filter((c) => admin() || c.owner === me().name);

function view(c: StoredCluster): Cluster {
  const rest: StoredCluster = { ...c };
  delete rest.readyAt;
  delete rest.goneAt;
  const own = c.owner === me().name;
  const may = (p: string) => !c.deleting && me().permissions.global.includes(p) && (own || admin());
  return { ...rest, own, actions: { extend: may('clusters:update'), delete: may('clusters:delete'), kubeconfig: may('kubeconfig:read') && own } };
}

function found(name: string): StoredCluster | undefined {
  settle();
  return visible().find((c) => c.name === name);
}

function record(action: string, cluster: string | null): void {
  state.audit.unshift({ id: (state.audit[0]?.id ?? 0) + 1, at: new Date().toISOString(), principal: me().name, principalKind: 'user', roles: state.role, action, cluster, detail: { auth: 'browser', channel: 'rest' } });
  save();
}

function totals() {
  const mine = state.clusters.filter((c) => c.owner === me().name);
  const sum = (f: (c: StoredCluster) => string) => mine.reduce((n, c) => n + Number.parseInt(f(c), 10), 0);
  const used = { clusters: mine.length, cpu: sum((c) => c.budget.cpu), memory: sum((c) => c.budget.memory), storage: sum((c) => c.budget.storage) };
  const shape = (clusters: number, cpu: number, memory: number, storage: number) => ({ clusters, cpu: String(cpu), memory: `${String(memory)}Gi`, storage: `${String(storage)}Gi` });
  return {
    limits: shape(LIMITS.clusters, LIMITS.cpu, LIMITS.memoryGi, LIMITS.storageGi),
    used: shape(used.clusters, used.cpu, used.memory, used.storage),
    remaining: shape(Math.max(0, LIMITS.clusters - used.clusters), Math.max(0, LIMITS.cpu - used.cpu), Math.max(0, LIMITS.memoryGi - used.memory), Math.max(0, LIMITS.storageGi - used.storage)),
  };
}

export const handlers = [
  http.all(`${API}/*`, async ({ request }) => {
    const url = new URL(request.url);
    const body: unknown = request.method === 'GET' ? null : await request.clone().json().catch(() => null);
    calls.push({ method: request.method, path: `${url.pathname}${url.search}`, body, csrf: request.headers.get('X-FransHub-Request') });
    await delay(20);
    if (state.signedOut) return fail(401, 'unauthorized', 'Authentication required');
    return undefined;
  }),
  http.post('/auth/logout', () => {
    if (state.ssoOff) return fail(404, 'sso_disabled', 'single sign-on is not configured');
    return HttpResponse.json({ loggedOut: !state.signedOut });
  }),

  http.get(`${API}/me`, () => HttpResponse.json(me())),
  http.get(`${API}/info`, () => HttpResponse.json(infoFor(state.role))),
  http.get(`${API}/profiles`, () => HttpResponse.json({ items: PROFILES, ...totals() })),

  http.get(`${API}/clusters`, () => {
    settle();
    return HttpResponse.json({ items: visible().map(view).sort((a, b) => a.name.localeCompare(b.name)), next: null });
  }),
  http.post(`${API}/clusters`, async ({ request }) => {
    const body = (await request.json()) as CreateCluster;
    const profile = PROFILES.find((p) => p.name === body.profile);
    if (!profile) return fail(400, 'unknown_profile', 'no such profile');
    if (state.clusters.some((c) => c.name === body.name)) return fail(409, 'name_taken', 'this cluster name is not available');
    const ttl = body.ttl ?? profile.defaultTtl;
    const hours = Number.parseInt(ttl, 10) * (ttl.endsWith('d') ? 24 : 1);
    const cluster = { ...makeCluster(body.name, me().name, profile, ttl, hours), readyAt: Date.now() + state.transitionMs };
    state.clusters.push(cluster);
    record('cluster.create', body.name);
    return HttpResponse.json(view(cluster), { status: 201 });
  }),
  http.get(`${API}/clusters/:name`, ({ params }) => {
    const c = found(String(params.name));
    return c ? HttpResponse.json(view(c)) : fail(404, 'not_found', 'cluster not found');
  }),
  http.patch(`${API}/clusters/:name`, async ({ params, request }) => {
    const c = found(String(params.name));
    if (!c) return fail(404, 'not_found', 'cluster not found');
    const { ttl } = (await request.json()) as { ttl: string };
    const hours = Number.parseInt(ttl, 10) * (ttl.endsWith('d') ? 24 : 1);
    c.ttl = ttl;
    c.expiresAt = new Date(Date.parse(c.createdAt ?? '') + hours * 3_600_000).toISOString();
    record('cluster.update', c.name);
    return HttpResponse.json(view(c));
  }),
  http.delete(`${API}/clusters/:name`, ({ params }) => {
    const c = found(String(params.name));
    if (!c) return fail(404, 'not_found', 'cluster not found');
    c.deleting = true;
    c.goneAt = Date.now() + state.transitionMs;
    record('cluster.delete', c.name);
    return new HttpResponse(null, { status: 202 });
  }),
  http.get(`${API}/clusters/:name/events`, ({ params }) => {
    const c = found(String(params.name));
    if (!c) return fail(404, 'not_found', 'cluster not found');
    return HttpResponse.json({
      items: [
        { type: 'Normal', reason: c.phase === 'Ready' ? 'Ready' : 'Provisioning', message: c.phase === 'Ready' ? 'Virtual cluster is ready' : 'Creating the control plane', count: 1, lastSeen: new Date().toISOString() },
        { type: 'Normal', reason: 'Created', message: 'Namespaces created', count: 2, lastSeen: c.createdAt },
      ],
    });
  }),
  http.post(`${API}/clusters/:name/kubeconfig`, ({ params }) => {
    const c = found(String(params.name));
    if (!c) return fail(404, 'not_found', 'cluster not found');
    if (c.phase !== 'Ready') return fail(409, 'kubeconfig_not_ready', 'the kubeconfig is not ready; try again later');
    record('kubeconfig.download', c.name);
    return HttpResponse.json({ kind: 'temporary', kubeconfig: MOCK_KUBECONFIG, expiresAt: new Date(Date.now() + 23 * 3_600_000).toISOString() });
  }),

  http.get(`${API}/tokens`, () => HttpResponse.json({ items: state.tokens.filter((t) => admin() || t.owner === me().name) })),
  http.post(`${API}/tokens`, async ({ request }) => {
    const body = (await request.json()) as CreateToken;
    const info: Token = {
      id: `00000000-0000-4000-8000-${String(state.tokens.length + 1).padStart(12, '0')}`,
      name: body.name,
      owner: me().name,
      permissions: body.permissions,
      description: body.description ?? null,
      createdAt: new Date().toISOString(),
      expiresAt: new Date(Date.now() + (body.expiresInDays ?? 30) * 86_400_000).toISOString(),
      lastUsedAt: null,
      revokedAt: null,
      status: 'active',
    };
    state.tokens.push(info);
    record('token.create', null);
    return HttpResponse.json({ token: MOCK_TOKEN_VALUE, info }, { status: 201 });
  }),
  http.delete(`${API}/tokens/:id`, ({ params }) => {
    const t = state.tokens.find((x) => x.id === params.id);
    if (!t) return fail(404, 'not_found', 'token not found');
    t.status = 'revoked';
    t.revokedAt = new Date().toISOString();
    record('token.revoke', null);
    return new HttpResponse(null, { status: 204 });
  }),

  http.get(`${API}/audit`, ({ request }) => {
    if (!me().permissions.global.includes('audit:read')) return fail(403, 'forbidden', 'requires permission audit:read');
    const q = new URL(request.url).searchParams;
    const action = q.get('action');
    const before = Number(q.get('before') ?? Number.MAX_SAFE_INTEGER);
    const rows = state.audit.filter(
      (r) =>
        r.id < before &&
        (!action || (action.endsWith('*') ? r.action.startsWith(action.slice(0, -1)) : r.action === action)) &&
        (!q.get('principal') || r.principal === q.get('principal')) &&
        (!q.get('cluster') || r.cluster === q.get('cluster')),
    );
    const limit = Math.min(Number(q.get('limit') ?? 50), 4);
    const items = rows.slice(0, limit);
    return HttpResponse.json({ items, nextBefore: rows.length > limit ? items[items.length - 1]?.id : null });
  }),
];
