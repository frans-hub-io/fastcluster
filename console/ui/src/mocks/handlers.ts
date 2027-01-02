import { delay, http, HttpResponse } from 'msw';
import type { ChangePassword, CreatePerson, HealthNote, HealthState, LimitedResource, LocalAccount, Cluster, Timeline, TimelineEntry, ClusterUsage, CreateCluster, CreateRobot, CreateToken, EndedAccess, OwnerKind, OwnerRef, PendingLogin, Person, Quota, RefusedSignIn, ReservedName, SignIn, Robot, Resources, Team, Token, Totals, UsageReport } from '../api/types';
import { infoFor, initialAudit, initialClusters, initialNames, initialRobots, initialTokens, LIMITS, makeCluster, markUsed, meFor, PROFILES, ready, ROBOT_PERMISSIONS, SUPPORT, TEAMS, type MockRole, type StoredCluster, type StoredRobot } from './fixtures';
import { bytesText, cpuText } from '../lib/budget';
import HEALTH from './health.json';
import { parseMilli } from '../lib/quantity';

const API = '/api/v1';
const STATE_KEY = 'fastcluster-mock-state';

export const MOCK_TOKEN_VALUE = 'fc_mock-token-value-0123456789abcdef';
export const MOCK_PASSWORD = 'three quiet wooden boats';
export const MOCK_ONE_TIME = 'mock-one-time-password';
export const MOCK_CODE = 'BCDF-GHJK';
export const MOCK_KUBECONFIG = 'apiVersion: v1\nkind: Config\nclusters:\n- name: fastcluster-demo\n  cluster:\n    server: https://demo.clusters.example.com\nusers:\n- name: fastcluster-demo\n  user:\n    exec:\n      command: fastcluster\n';

interface State {
  role: MockRole;
  signedOut: boolean;
  ssoOff: boolean;
  localOn: boolean;
  /** The caller has a local account. */
  localMe: boolean;
  local: Record<string, LocalAccount>;
  passwords: Record<string, string>;
  clusters: StoredCluster[];
  tokens: Token[];
  robots: StoredRobot[];
  names: ReservedName[];
  sessions: Record<string, number>;
  accounts: string[];
  transitionMs: number;
  audit: ReturnType<typeof initialAudit>;
  requireTeam: boolean;
  staleSince: string | null;
  loginPending: boolean;
  loginSameAddress: boolean | null;
  refusedSignIn: RefusedSignIn | null;
}

/** A person whose sign-in strangers and a browser of their own have blocked. */
export function blockedAccounts(): Record<string, LocalAccount> {
  const since = (minutes: number) => new Date(Date.now() - minutes * 60_000).toISOString();
  const blocked = [
    { knownBrowser: true, step: 1, since: since(2), clientAddress: '198.51.100.7' },
    { knownBrowser: false, step: 3, since: since(180), clientAddress: '2001:db8:1f:22::a9' },
  ];
  return { 'noor@example.com': localAccount(['payments-developers'], { lastSignInAt: since(600), blocked }) };
}

const inAWeek = () => new Date(Date.now() + 7 * 86_400_000).toISOString();

function localAccount(groups: string[], more: Partial<LocalAccount> = {}): LocalAccount {
  return { groups, access: groups.length > 0, disabled: false, mustChangePassword: false, passwordUntil: null, blocked: [], createdAt: new Date(Date.now() - 86_400_000).toISOString(), lastSignInAt: null, ...more };
}

function fresh(): State {
  return { role: 'admin', signedOut: false, ssoOff: false, localOn: false, localMe: false, local: { 'noor@example.com': localAccount(['payments-developers'], { lastSignInAt: new Date(Date.now() - 3_600_000).toISOString() }) }, passwords: { 'noor@example.com': MOCK_PASSWORD }, clusters: initialClusters(), tokens: initialTokens(), robots: initialRobots(), names: initialNames(), sessions: { 'alex@example.com': 1, 'sam@example.com': 2 }, accounts: ['alex@example.com', 'sam@example.com'], transitionMs: 1500, audit: initialAudit(), requireTeam: false, staleSince: null, loginPending: true, loginSameAddress: true, refusedSignIn: null };
}

export let state: State = fresh();
export const calls: { method: string; path: string; body: unknown; csrf: string | null }[] = [];

export function resetMockState(): void {
  state = fresh();
  calls.length = 0;
}

/** Keeps the mock data across page loads in the browser; unused in unit tests. */
export function persistMockState(init: Partial<Pick<State, 'role' | 'signedOut' | 'ssoOff' | 'localOn' | 'localMe' | 'clusters' | 'refusedSignIn'>>): void {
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
const me = () => ({ ...meFor(state.role), localAccount: state.localMe });
const inTeamOf = (c: StoredCluster, p: string) => (c.team ? (me().permissions.scopes[c.team]?.includes(p) ?? false) : false);
const leads = (c: StoredCluster) => inTeamOf(c, 'teams:lead');
const owns = (c: StoredCluster) => c.ownerKind === 'User' && c.owner === me().name;
const member = (c: StoredCluster) => c.ownerKind !== 'User' && inTeamOf(c, 'clusters:read');
const visible = () => state.clusters.filter((c) => admin() || owns(c) || member(c) || leads(c));
const manages = (team: string) => admin() || (me().permissions.scopes[team]?.includes('teams:lead') ?? false);

const grantable = (team: string) => ROBOT_PERMISSIONS.map((p) => p.name).filter((p) => admin() || (me().permissions.scopes[team]?.includes(p) ?? false));

function newOwners(c: StoredCluster): OwnerKind[] {
  const kinds: OwnerKind[] = [];
  if (c.deleting) return kinds;
  if (!c.team && (admin() || (owns(c) && Object.keys(TEAMS).some((t) => holds('clusters:create', t))))) kinds.push('Team');
  if (c.team && c.ownerKind !== 'Team' && (admin() || leads(c) || (owns(c) && inTeamOf(c, 'clusters:create')))) kinds.push('Team');
  if (c.team && (admin() || leads(c))) kinds.push('Robot');
  if (admin()) kinds.push('User');
  return kinds;
}

const ORDER: HealthState[] = ['Broken', 'Attention', 'Updating', 'Starting', 'Ok'];

/** As `health.rs`; a test there compares the texts. */
function healthOf(c: StoredCluster): Cluster['health'] {
  if (c.deleting) return { state: 'Deleting', notes: [] };
  const notes: HealthNote[] = [];
  if (c.phase === 'Provisioning') notes.push({ state: 'Starting', condition: 'Ready', summary: 'The cluster is starting.', advice: 'This normally takes about a minute. The page shows when it is ready.', who: 'Nobody', since: null });
  for (const x of c.conditions) {
    const known = HEALTH.find((h) => h.condition === x.type && h.status === x.status && h.reason === x.reason);
    const explained = x.type === 'Ready' && (c.phase !== 'Ready' || c.conditions.some((o) => o.reason === 'Updating'));
    if (known && !explained) notes.push({ state: known.state as HealthState, condition: x.type, summary: known.summary, advice: known.advice, who: known.who as HealthNote['who'], since: x.lastTransitionTime ?? null });
  }
  if (c.refused.length) notes.push({ state: 'Attention', condition: null, summary: 'The host refuses fields of objects in the cluster.', advice: 'The list of refused fields says what to change in each.', who: 'You', since: null });
  notes.sort((a, b) => ORDER.indexOf(a.state) - ORDER.indexOf(b.state));
  return { state: notes[0]?.state ?? 'Ok', notes };
}

const ACTIONS: Record<string, TimelineEntry['kind']> = { 'cluster.create': 'Created', 'cluster.keep': 'Kept', 'cluster.owner': 'OwnerChanged', 'cluster.delete': 'DeletionRequested', 'credential.issue': 'CredentialIssued' };

/** As `timeline.rs`: without audit:read nobody else has a name, and only the own credentials are there. */
function timelineOf(c: StoredCluster): Timeline {
  const auditor = me().permissions.global.includes('audit:read');
  const blank = { firstAt: null, count: 1, you: false, by: null, toKind: null, toName: null, warning: false, reason: null, message: null };
  const items: TimelineEntry[] = state.audit
    .filter((r) => r.cluster === c.name && ACTIONS[r.action] && r.action !== 'cluster.create' && (auditor || r.action !== 'credential.issue' || r.principal === me().name))
    .map((r) => {
      const { newOwner, newOwnerKind } = r.detail as { newOwner?: string; newOwnerKind?: OwnerKind };
      return { ...blank, kind: ACTIONS[r.action] ?? 'Other', at: r.at, you: r.principal === me().name, by: auditor ? r.principal : null, toKind: newOwnerKind ?? null, toName: auditor || newOwnerKind === 'Team' ? (newOwner ?? null) : null };
    });
  const made = state.audit.find((r) => r.cluster === c.name && r.action === 'cluster.create');
  if (c.createdAt) items.push({ ...blank, kind: 'Created', at: c.createdAt, you: made?.principal === me().name, by: auditor ? (made?.principal ?? null) : null });
  for (const e of eventsOf(c)) items.push({ ...blank, kind: 'Event', at: e.lastSeen, count: e.count, warning: e.type === 'Warning', reason: e.reason, message: e.message });
  return { items: items.sort((a, b) => b.at.localeCompare(a.at)), more: false, eventsMissing: false };
}

/** The operator writes an event when the condition Ready changes, and when the end comes near. */
function eventsOf(c: StoredCluster) {
  const is = c.conditions.find((x) => x.type === 'Ready');
  const events = is?.lastTransitionTime && c.phase !== 'Provisioning' ? [{ type: is.status === 'True' ? 'Normal' : 'Warning', reason: is.reason, message: is.status === 'True' ? 'the virtual cluster is ready' : is.message || 'the control plane is not ready', count: 1, lastSeen: is.lastTransitionTime }] : [];
  const end = c.conditions.find((x) => x.type === 'Expiring');
  if (end?.lastTransitionTime) events.push({ type: 'Warning', reason: 'Expiring', message: end.message, count: 1, lastSeen: end.lastTransitionTime });
  // The host forgets its events after an hour.
  return events.filter((e) => Date.now() - Date.parse(e.lastSeen) < 3_600_000);
}

function view(c: StoredCluster): Cluster {
  const rest: StoredCluster = { ...c };
  delete rest.readyAt;
  delete rest.goneAt;
  delete rest.idleDays;
  const own = owns(c);
  const may = (p: string) => !c.deleting && me().permissions.global.includes(p) && (own || admin() || member(c) || leads(c));
  return { ...rest, health: healthOf(c), own, actions: { keep: may('clusters:update'), delete: may('clusters:delete'), kubeconfig: may('clusters:connect') && (own || member(c)), owner: newOwners(c) } };
}

function found(name: string): StoredCluster | undefined {
  settle();
  return visible().find((c) => c.name === name);
}

function record(action: string, cluster: string | null, more: Record<string, unknown> = {}): void {
  state.audit.unshift({ id: (state.audit[0]?.id ?? 0) + 1, at: new Date().toISOString(), principal: me().name, principalKind: 'user', roles: state.role, action, cluster, detail: { auth: 'browser', channel: 'rest', ...more } });
  save();
}

const KEYS = ['cpu', 'memory', 'storage'] as const;
const milli = (v: string | null | undefined) => parseMilli(v ?? '0') ?? 0n;

function sum(list: StoredCluster[], of: (c: StoredCluster) => Partial<Record<string, string>> | null | undefined): Resources {
  const total = (key: (typeof KEYS)[number]) => list.reduce((n, c) => n + milli(of(c)?.[key]), 0n);
  return { cpu: cpuText(total('cpu')), memory: bytesText(total('memory')), storage: bytesText(total('storage')) };
}
const grantedTo = (list: StoredCluster[]): Totals => ({ clusters: list.length, ...sum(list, (c) => ({ ...c.budget, pods: '' })) });
const usedBy = (list: StoredCluster[]) => sum(list, (c) => c.used as Record<string, string> | null);
type Share = { share: number; shareOf: LimitedResource | null };
function highest(shares: [LimitedResource, number, number][]): Share {
  let out: Share = { share: 0, shareOf: null };
  for (const [shareOf, part, whole] of shares) {
    const share = whole === 0 ? 0 : Math.round((part / whole) * 1000) / 10;
    if (share > out.share) out = { share, shareOf };
  }
  return out;
}
const amounts = (part: Resources, whole: Resources) => KEYS.map((k): [LimitedResource, number, number] => [k, Number(milli(part[k])), Number(milli(whole[k]))]);

function quota(list: StoredCluster[], limit: Totals, configured = false): Quota {
  const granted = grantedTo(list);
  const left = (k: (typeof KEYS)[number]) => {
    const n = milli(limit[k]) - milli(granted[k]);
    return (k === 'cpu' ? cpuText : bytesText)(n > 0n ? n : 0n);
  };
  return {
    limit,
    origin: { kind: configured ? 'configuration' : 'default' },
    granted,
    used: usedBy(list),
    remaining: { clusters: Math.max(0, limit.clusters - granted.clusters), cpu: left('cpu'), memory: left('memory'), storage: left('storage') },
    ...highest([['clusters', granted.clusters, limit.clusters], ...amounts(granted, limit)]),
  };
}

const ownedBy = (name: string) => state.clusters.filter((c) => c.ownerKind === 'User' && c.owner === name);
const robotTokensOf = (name: string) => state.robots.flatMap((robot) => robot.tokens.filter((t) => t.createdBy === name && t.status === 'active').map((token) => ({ token, robot })));
const inTeam = (name: string) => state.clusters.filter((c) => c.team === name);
const teamQuota = (name: string) => quota(inTeam(name), TEAMS[name]?.limit ?? LIMITS, TEAMS[name]?.configured);
const holds = (perm: string, team: string) => me().permissions.global.includes('clusters:admin') || (me().permissions.scopes[team]?.includes(perm) ?? false);

function totals() {
  const q = quota(ownedBy(me().name), LIMITS);
  return { limits: q.limit, used: q.granted, remaining: q.remaining };
}

function clusterUsage(c: StoredCluster): ClusterUsage {
  const granted = sum([c], (x) => ({ ...x.budget, pods: '' }));
  const used = usedBy([c]);
  return { name: c.name, owner: c.owner, ownerKind: c.ownerKind, team: c.team, profile: c.profile, state: c.deleting ? 'Deleting' : (c.phase ?? 'Pending'), health: healthOf(c).state, expiring: c.expiring, expiresAt: c.expiresAt, idleSince: c.idleDays ? new Date(Date.now() - c.idleDays * 86_400_000).toISOString() : null, granted, used, ...highest(amounts(used, granted)), open: visible().includes(c) };
}

function usage(scope: string): UsageReport | null {
  const everything = me().permissions.global.includes('usage:read');
  const report = (label: string, list: StoredCluster[], rest: Partial<UsageReport>): UsageReport => ({ scope: label, quota: null, granted: grantedTo(list), used: usedBy(list), clusters: list.map(clusterUsage), members: null, subjects: null, host: null, staleSince: state.staleSince, ...rest });
  const people = [...new Set(state.clusters.filter((c) => c.ownerKind === 'User').map((c) => c.owner))];
  if (scope === 'all') {
    if (!everything) return null;
    const subjects = [...Object.keys(TEAMS).map((name) => ({ kind: 'team' as const, name, known: true, quota: teamQuota(name) })), ...people.map((name) => ({ kind: 'owner' as const, name, known: true, quota: quota(ownedBy(name), LIMITS) }))];
    return report('all', state.clusters, { subjects, host: { nodes: 3, cpu: '48', memory: '192Gi' } });
  }
  if (scope.startsWith('team:')) {
    const name = scope.slice(5);
    if (!TEAMS[name] || !holds('clusters:read', name)) return null;
    const list = inTeam(name);
    if (!everything && !holds('usage:read', name)) return { ...report(scope, list, { quota: teamQuota(name) }), clusters: [] };
    const limit = teamQuota(name).limit;
    const members = people
      .map((p) => ({ name: p, list: list.filter((c) => c.ownerKind === 'User' && c.owner === p) }))
      .filter((m) => m.list.length > 0)
      .map((m) => {
        const { share, shareOf } = quota(m.list, limit);
        return { name: m.name, granted: grantedTo(m.list), used: usedBy(m.list), share, shareOf };
      });
    return report(scope, list, { quota: teamQuota(name), members });
  }
  const name = scope === 'me' ? me().name : scope.slice(6);
  if (name !== me().name && !everything) return null;
  return report(`owner:${name}`, ownedBy(name), { quota: quota(ownedBy(name), LIMITS) });
}

function newToken(body: CreateToken, owner: string, n: number): Token {
  return {
    id: `00000000-0000-4000-8000-${String(n).padStart(12, '0')}`,
    name: body.name,
    owner,
    createdBy: me().name,
    permissions: body.permissions,
    description: body.description ?? null,
    createdAt: new Date().toISOString(),
    expiresAt: new Date(Date.now() + (body.expiresInDays ?? 30) * 86_400_000).toISOString(),
    lastUsedAt: null,
    revokedAt: null,
    status: 'active',
  };
}

function endAccess(name: string): EndedAccess {
  const sessions = state.sessions[name] ?? 0;
  const active = state.tokens.filter((t) => t.owner === name && t.status === 'active');
  for (const t of active) Object.assign(t, { status: 'revoked', revokedAt: new Date().toISOString() });
  state.sessions = Object.fromEntries(Object.entries(state.sessions).filter(([k]) => k !== name));
  const ofRobots = robotTokensOf(name);
  for (const { token } of ofRobots) Object.assign(token, { status: 'revoked', revokedAt: new Date().toISOString() });
  const robotTokens = ofRobots.map(({ token, robot }) => ({ id: token.id, name: token.name, robot: { team: robot.team, name: robot.name } }));
  return { sessions, tokens: active.length, robotTokens };
}

export const handlers = [
  http.get(`${API}/sign-in-help`, () => HttpResponse.json({ support: SUPPORT, refused: state.refusedSignIn, local: state.localOn, oidc: !state.ssoOff })),
  http.post(`${API}/sign-in`, async ({ request }) => {
    const { name, password, newPassword } = (await request.json()) as SignIn;
    calls.push({ method: 'POST', path: `${API}/sign-in`, body: { name, password, newPassword }, csrf: request.headers.get('X-FransHub-Request') });
    const account = state.local[name];
    if (!account || account.disabled || account.blocked.length || state.passwords[name] !== password) return fail(403, 'wrong_password', 'The name or the password is wrong, or sign-in is blocked for now. If this goes on, ask your team lead or administrator.');
    if (account.mustChangePassword && !newPassword) return fail(403, 'password_change_required', 'this is a one-time password: choose a new one');
    if (newPassword === 'password1234') return fail(400, 'weak_password', 'this password is too common');
    if (newPassword) state.passwords[name] = newPassword;
    account.mustChangePassword = false;
    account.passwordUntil = null;
    Object.assign(state, { signedOut: false, localMe: true });
    save();
    return new HttpResponse(null, { status: 204 });
  }),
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
  http.get(`${API}/profiles`, () => HttpResponse.json({ items: PROFILES, requireTeam: state.requireTeam, ...totals() })),

  http.get(`${API}/usage`, ({ request }) => {
    settle();
    const report = usage(new URL(request.url).searchParams.get('scope') ?? 'me');
    return report ? HttpResponse.json(report) : fail(404, 'not_found', 'usage scope not found');
  }),
  http.get(`${API}/teams`, () => {
    const items: Team[] = Object.keys(TEAMS)
      .filter((t) => holds('clusters:read', t))
      .map((name) => ({ name, known: true, create: holds('clusters:create', name), usage: holds('usage:read', name), lead: me().permissions.scopes[name]?.includes('teams:lead') ?? false, quota: teamQuota(name) }));
    return HttpResponse.json({ items });
  }),

  http.get(`${API}/clusters`, () => {
    settle();
    return HttpResponse.json({ items: visible().map(view).sort((a, b) => a.name.localeCompare(b.name)), next: null, staleSince: state.staleSince });
  }),
  http.post(`${API}/clusters`, async ({ request }) => {
    const body = (await request.json()) as CreateCluster;
    const profile = PROFILES.find((p) => p.name === body.profile);
    if (!profile) return fail(400, 'unknown_profile', 'no such profile');
    if (state.requireTeam && !body.team) return fail(400, 'team_required', 'choose a team: this installation has no clusters without one');
    if (state.clusters.some((c) => c.name === body.name && owns(c))) return fail(409, 'already_yours', 'you already have a cluster with this name', { cluster: body.name, deleting: false });
    if (state.clusters.some((c) => c.name === body.name)) return fail(409, 'name_taken', 'this cluster name is not available');
    const cluster = { ...makeCluster(body.name, me().name, profile, Number.parseInt(profile.maxAge, 10) * 24, 0, body.team ?? null), readyAt: Date.now() + state.transitionMs };
    markUsed(cluster);
    cluster.lastActivity = null;
    if (body.owner?.kind === 'Team' && body.team) Object.assign(cluster, { owner: body.team, ownerKind: 'Team' });
    state.clusters.push(cluster);
    record('cluster.create', body.name);
    return HttpResponse.json(view(cluster), { status: 201 });
  }),
  http.get(`${API}/clusters/:name`, ({ params }) => {
    const c = found(String(params.name));
    return c ? HttpResponse.json(view(c)) : fail(404, 'not_found', 'cluster not found');
  }),
  http.post(`${API}/clusters/:name/keep`, ({ params }) => {
    const c = found(String(params.name));
    if (!c) return fail(404, 'not_found', 'cluster not found');
    markUsed(c);
    record('cluster.keep', c.name);
    return HttpResponse.json(view(c));
  }),
  http.put(`${API}/clusters/:name/owner`, async ({ params, request }) => {
    const c = found(String(params.name));
    if (!c) return fail(404, 'not_found', 'cluster not found');
    const { kind, name } = (await request.json()) as OwnerRef;
    if (!newOwners(c).includes(kind)) return fail(403, 'owner_not_allowed', 'you may not give the cluster to this owner');
    const owner = kind === 'Team' ? (c.team ?? name) : name;
    if (!owner) return fail(400, 'bad_request', 'the name of the owner is missing');
    if (kind === 'User' && ownedBy(owner).length >= LIMITS.clusters) return fail(409, 'limit_exceeded', 'the limit on clusters per owner would be exceeded');
    if (kind === 'Team') c.team = owner;
    Object.assign(c, { ownerKind: kind, owner });
    record('cluster.owner', c.name, { newOwner: owner, newOwnerKind: kind });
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
    return HttpResponse.json({ items: eventsOf(c) });
  }),
  http.get(`${API}/clusters/:name/timeline`, ({ params }) => {
    const c = found(String(params.name));
    return c ? HttpResponse.json(timelineOf(c)) : fail(404, 'not_found', 'cluster not found');
  }),
  http.get(`${API}/clusters/:name/kubeconfig`, ({ params }) => {
    const c = found(String(params.name));
    if (!c) return fail(404, 'not_found', 'cluster not found');
    if (c.phase !== 'Ready') return fail(409, 'kubeconfig_not_ready', 'the kubeconfig is not ready; try again later');
    return HttpResponse.json({ kubeconfig: MOCK_KUBECONFIG });
  }),

  http.post(`${API}/logins/find`, async ({ request }) => {
    const { code } = (await request.json()) as { code: string };
    if (!state.loginPending || code !== MOCK_CODE) return fail(404, 'not_found', 'no sign-in waits for this code: it has a typing error, is older than ten minutes or was used');
    const now = Date.now();
    return HttpResponse.json({
      client: 'sams-laptop',
      address: '203.0.113.24',
      sameAddress: state.loginSameAddress,
      startedAt: new Date(now - 30_000).toISOString(),
      expiresAt: new Date(now + 570_000).toISOString(),
      permissions: ROBOT_PERMISSIONS.map((p) => p.name),
      tokenHours: 12,
    } satisfies PendingLogin);
  }),
  http.post(`${API}/logins/decide`, async ({ request }) => {
    const { code, confirm } = (await request.json()) as { code: string; confirm: boolean };
    if (!state.loginPending || code !== MOCK_CODE) return fail(404, 'not_found', 'no sign-in waits for this code: it has a typing error, is older than ten minutes or was used');
    state.loginPending = false;
    if (confirm) state.tokens.push(newToken({ name: 'fastcluster on sams-laptop', permissions: ROBOT_PERMISSIONS.map((p) => p.name) }, me().name, state.tokens.length + 1));
    record(confirm ? 'login.confirm' : 'login.refuse', null);
    return new HttpResponse(null, { status: 204 });
  }),

  http.get(`${API}/tokens`, () => HttpResponse.json({ items: state.tokens.filter((t) => admin() || t.owner === me().name) })),
  http.post(`${API}/tokens`, async ({ request }) => {
    const body = (await request.json()) as CreateToken;
    const info = newToken(body, me().name, state.tokens.length + 1);
    state.tokens.push(info);
    record('token.create', null);
    return HttpResponse.json({ token: MOCK_TOKEN_VALUE, info }, { status: 201 });
  }),
  http.delete(`${API}/tokens`, ({ request }) => {
    const owner = new URL(request.url).searchParams.get('owner');
    if (!owner) return fail(400, 'bad_request', 'owner is missing');
    if (owner !== me().name && !admin()) return fail(403, 'forbidden', 'requires permission tokens:admin');
    const active = state.tokens.filter((t) => t.owner === owner && t.status === 'active');
    for (const t of active) Object.assign(t, { status: 'revoked', revokedAt: new Date().toISOString() });
    record('token.revoke', null);
    return HttpResponse.json({ revoked: active.length });
  }),
  http.delete(`${API}/tokens/:id`, ({ params }) => {
    const t = [...state.tokens, ...state.robots.flatMap((r) => r.tokens)].find((x) => x.id === params.id);
    if (!t) return fail(404, 'not_found', 'token not found');
    t.status = 'revoked';
    t.revokedAt = new Date().toISOString();
    record('token.revoke', null);
    return new HttpResponse(null, { status: 204 });
  }),

  http.get(`${API}/robots`, () =>
    HttpResponse.json({
      items: state.robots.filter((r) => manages(r.team)).map((r): Robot => ({ ...r, known: true, grantable: grantable(r.team), clusters: inTeam(r.team).filter((c) => c.ownerKind === 'Robot' && c.owner === r.name).map((c) => c.name) })),
      teams: Object.keys(TEAMS).filter(manages),
      permissions: ROBOT_PERMISSIONS,
    }),
  ),
  http.post(`${API}/robots`, async ({ request }) => {
    const body = (await request.json()) as CreateRobot;
    if (state.robots.some((r) => r.team === body.team && r.name === body.name)) return fail(409, 'robot_exists', 'the team already has a robot with this name');
    const robot: StoredRobot = { team: body.team, name: body.name, description: body.description ?? null, createdBy: me().name, createdAt: new Date().toISOString(), tokens: [] };
    state.robots.push(robot);
    record('robot.create', null);
    return HttpResponse.json({ ...robot, known: true, grantable: grantable(robot.team), clusters: [] }, { status: 201 });
  }),
  http.delete(`${API}/robots/:team/:name`, ({ params }) => {
    state.robots = state.robots.filter((r) => r.team !== params.team || r.name !== params.name);
    record('robot.delete', null);
    return new HttpResponse(null, { status: 204 });
  }),
  http.post(`${API}/robots/:team/:name/tokens`, async ({ params, request }) => {
    const robot = state.robots.find((r) => r.team === params.team && r.name === params.name);
    if (!robot) return fail(404, 'not_found', 'robot not found');
    const body = (await request.json()) as CreateToken;
    const missing = body.permissions.find((p) => !grantable(robot.team).includes(p));
    if (missing) return fail(403, 'forbidden', `you can give a robot only permissions that you have in its team, and you do not have ${missing} there`);
    const info = newToken(body, `robot:${robot.team}/${robot.name}`, 200 + robot.tokens.length);
    robot.tokens.push(info);
    record('token.create', null);
    return HttpResponse.json({ token: MOCK_TOKEN_VALUE, info }, { status: 201 });
  }),

  http.get(`${API}/people`, () => {
    if (!admin()) return fail(403, 'forbidden', 'requires permission tokens:admin');
    const active = state.tokens.filter((t) => t.status === 'active');
    const names = [...new Set([...state.accounts, ...Object.keys(state.local), ...active.map((t) => t.owner), ...state.robots.flatMap((r) => r.tokens.filter((t) => t.status === 'active').map((t) => t.createdBy)), ...state.clusters.filter((c) => c.ownerKind === 'User').map((c) => c.owner)])].sort();
    const items = names.map((name): Person => ({ name, sessions: state.sessions[name] ?? 0, tokens: active.filter((t) => t.owner === name).length, robotTokens: robotTokensOf(name).length, clusters: ownedBy(name).length, account: state.accounts.includes(name) || name in state.local, local: state.local[name] ?? null }));
    return HttpResponse.json({ items, groups: ['payments-developers', 'payments-leads', 'platform-admins'] });
  }),
  http.post(`${API}/people`, async ({ request }) => {
    const { name, groups } = (await request.json()) as CreatePerson;
    if (name in state.local || state.accounts.includes(name)) return fail(409, 'name_taken', 'another account has this name');
    state.local[name] = localAccount(groups ?? [], { mustChangePassword: true, passwordUntil: inAWeek() });
    state.passwords[name] = MOCK_ONE_TIME;
    record('account.create', null);
    return HttpResponse.json({ name, password: MOCK_ONE_TIME, validUntil: inAWeek() }, { status: 201 });
  }),
  http.post(`${API}/people/:name/password`, ({ params }) => {
    const name = String(params.name);
    Object.assign(state.local[name] ?? {}, { mustChangePassword: true, passwordUntil: inAWeek() });
    if (state.local[name]) state.local[name].blocked = [];
    state.passwords[name] = MOCK_ONE_TIME;
    state.sessions[name] = 0;
    record('account.password.reset', null);
    return HttpResponse.json({ name, password: MOCK_ONE_TIME, validUntil: inAWeek() });
  }),
  http.post(`${API}/people/:name/unlock`, ({ params }) => {
    const account = state.local[String(params.name)];
    if (!account) return fail(404, 'not_found', 'local account not found');
    account.blocked = [];
    record('account.unlock', null);
    return new HttpResponse(null, { status: 204 });
  }),
  http.get(`${API}/teams/:team/blocked-sign-ins`, ({ params }) => {
    const team = String(params.team);
    if (!manages(team)) return fail(403, 'forbidden', 'requires permission teams:lead');
    const items = Object.entries(state.local)
      .filter(([, a]) => a.blocked.length > 0 && a.groups.some((g) => g.startsWith(team)))
      .map(([name, a]) => ({ name, blocked: a.blocked }));
    return HttpResponse.json({ items });
  }),
  http.put(`${API}/people/:name/groups`, async ({ params, request }) => {
    const { groups } = (await request.json()) as { groups: string[] };
    Object.assign(state.local[String(params.name)] ?? {}, { groups, access: groups.length > 0 });
    record('account.groups', null);
    return new HttpResponse(null, { status: 204 });
  }),
  http.post(`${API}/people/:name/disable`, ({ params }) => {
    const name = String(params.name);
    Object.assign(state.local[name] ?? {}, { disabled: true });
    const ended = endAccess(name);
    record('account.disable', null);
    return HttpResponse.json(ended);
  }),
  http.post(`${API}/people/:name/enable`, ({ params }) => {
    Object.assign(state.local[String(params.name)] ?? {}, { disabled: false });
    record('account.enable', null);
    return new HttpResponse(null, { status: 204 });
  }),
  http.post(`${API}/password`, async ({ request }) => {
    const { password, newPassword } = (await request.json()) as ChangePassword;
    if (password !== MOCK_PASSWORD) return fail(403, 'wrong_password', 'The name or the password is wrong, or sign-in is blocked for now. If this goes on, ask your team lead or administrator.');
    return newPassword === 'password1234' ? fail(400, 'weak_password', 'this password is too common') : new HttpResponse(null, { status: 204 });
  }),
  http.delete(`${API}/people/:name/access`, ({ params }) => {
    const ended = endAccess(String(params.name));
    record('access.end', null);
    return HttpResponse.json(ended);
  }),
  http.delete(`${API}/people/:name/account`, ({ params }) => {
    const name = String(params.name);
    if (ownedBy(name).length) return fail(409, 'clusters_owned', 'this person still owns clusters');
    state.accounts = state.accounts.filter((n) => n !== name);
    state.local = Object.fromEntries(Object.entries(state.local).filter(([k]) => k !== name));
    record('access.release', null);
    return new HttpResponse(null, { status: 204 });
  }),

  http.get(`${API}/names`, () => (admin() ? HttpResponse.json({ items: state.names }) : fail(403, 'forbidden', 'requires permission clusters:admin'))),
  http.delete(`${API}/names/:name`, ({ params }) => {
    const name = String(params.name);
    if (!state.names.some((n) => n.name === name)) return fail(404, 'not_found', 'reserved name not found');
    state.names = state.names.filter((n) => n.name !== name);
    record('cluster.name.free', name);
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
