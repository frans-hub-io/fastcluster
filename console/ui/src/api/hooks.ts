import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { FAST_MS, inTransition, pollInterval, SLOW_MS } from '../lib/phase';
import { API, ApiError, request, withQuery } from './client';
import type { AuditList, BlockedPeople, ChangePassword, Cluster, ClusterList, CreateCluster, CreatePerson, CreateRobot, EndedAccess, EventList, Info, Kubeconfig, Me, OneTimePassword, OwnerRef, PendingLogin, PersonList, ProfileList, ReservedNameList, Robot, RobotList, RevokedTokens, SignIn, SignInHelp, TeamList, Timeline, Token, TokenList, UsageReport } from './types';

const MAX_PAGES = 20;

export const qk = {
  me: ['me'] as const,
  info: ['info'] as const,
  profiles: ['profiles'] as const,
  clusters: ['clusters'] as const,
  cluster: (name: string) => ['cluster', name] as const,
  events: (name: string) => ['events', name] as const,
  timeline: (name: string) => ['timeline', name] as const,
  help: ['sign-in-help'] as const,
  kubeconfig: (name: string) => ['kubeconfig', name] as const,
  tokens: ['tokens'] as const,
  teams: ['teams'] as const,
  robots: ['robots'] as const,
  people: ['people'] as const,
  blocked: (team: string) => ['blocked', team] as const,
  names: ['names'] as const,
  usage: (scope: string) => ['usage', scope] as const,
  audit: (f: AuditFilters) => ['audit', f] as const,
};

const clusterPath = (name: string) => `${API}/clusters/${encodeURIComponent(name)}`;

/** The console's own view of the caller; the query string keeps it out of the shell's translation. */
export function useConsoleMe() {
  return useQuery({ queryKey: qk.me, queryFn: () => request<Me>(`${API}/me`), staleTime: 60_000 });
}

export function useInfo() {
  return useQuery({ queryKey: qk.info, queryFn: () => request<Info>(`${API}/info`), staleTime: 60_000 });
}

export function useProfiles(enabled = true) {
  return useQuery({ queryKey: qk.profiles, queryFn: () => request<ProfileList>(`${API}/profiles`), enabled, staleTime: 0 });
}

export function useTeams(enabled = true) {
  return useQuery({ queryKey: qk.teams, queryFn: () => request<TeamList>(`${API}/teams`), enabled, staleTime: 0 });
}

export function useUsage(scope: string, enabled = true) {
  return useQuery({
    queryKey: qk.usage(scope),
    queryFn: () => request<UsageReport>(withQuery(`${API}/usage`, { scope })),
    enabled,
    staleTime: 0,
    refetchInterval: SLOW_MS,
    refetchOnWindowFocus: true,
  });
}

export async function fetchAllClusters(): Promise<{ items: Cluster[]; truncated: boolean; staleSince: string | null }> {
  const items: Cluster[] = [];
  let after: string | undefined;
  let staleSince: string | null = null;
  for (let page = 0; page < MAX_PAGES; page++) {
    const r = await request<ClusterList>(withQuery(`${API}/clusters`, { limit: 500, after }));
    items.push(...r.items);
    staleSince ??= r.staleSince ?? null;
    after = r.next ?? undefined;
    if (!after) return { items, truncated: false, staleSince };
  }
  return { items, truncated: true, staleSince };
}

export function useClusters(enabled = true) {
  return useQuery({
    enabled,
    queryKey: qk.clusters,
    queryFn: fetchAllClusters,
    staleTime: 0,
    refetchInterval: (q) => pollInterval(q.state.data?.items ?? []),
    refetchOnWindowFocus: true,
  });
}

export function useCluster(name: string) {
  return useQuery({
    queryKey: qk.cluster(name),
    queryFn: () => request<Cluster>(clusterPath(name)),
    staleTime: 0,
    refetchInterval: (q) => {
      if (q.state.error instanceof ApiError && q.state.error.status === 404) return false;
      return q.state.data && !inTransition(q.state.data) ? SLOW_MS : FAST_MS;
    },
    refetchOnWindowFocus: true,
  });
}

export function useEvents(name: string, interval: number) {
  return useQuery({
    queryKey: qk.events(name),
    queryFn: () => request<EventList>(`${clusterPath(name)}/events`),
    staleTime: 0,
    refetchInterval: interval,
    refetchOnWindowFocus: true,
  });
}

export function useTimeline(name: string, interval: number) {
  return useQuery({
    queryKey: qk.timeline(name),
    queryFn: () => request<Timeline>(`${clusterPath(name)}/timeline`),
    staleTime: 0,
    refetchInterval: interval,
    refetchOnWindowFocus: true,
  });
}

/** Works without a session: it says whom to ask and why this browser was refused. */
export function useSignInHelp(enabled = true) {
  return useQuery({ queryKey: qk.help, queryFn: () => request<SignInHelp>(`${API}/sign-in-help`), enabled, staleTime: 0, retry: false });
}

export function useCreateCluster() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (body: CreateCluster) => request<Cluster>(`${API}/clusters`, { method: 'POST', json: body }),
    onSuccess: (c) => {
      qc.setQueryData(qk.cluster(c.name), c);
      void qc.invalidateQueries({ queryKey: qk.clusters });
      void qc.invalidateQueries({ queryKey: qk.profiles });
      void qc.invalidateQueries({ queryKey: qk.teams });
    },
  });
}

export function useKeepCluster(name: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: () => request<Cluster>(`${clusterPath(name)}/keep`, { method: 'POST' }),
    onSuccess: (c) => {
      qc.setQueryData(qk.cluster(name), c);
      void qc.invalidateQueries({ queryKey: qk.clusters });
      void qc.invalidateQueries({ queryKey: qk.timeline(name) });
    },
  });
}

export function useDeleteCluster(name: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: () => request<undefined>(clusterPath(name), { method: 'DELETE' }),
    onSuccess: async () => {
      await qc.invalidateQueries({ queryKey: qk.cluster(name) });
      void qc.invalidateQueries({ queryKey: qk.clusters });
      void qc.invalidateQueries({ queryKey: qk.profiles });
      void qc.invalidateQueries({ queryKey: qk.teams });
    },
  });
}

export function useChangeOwner() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ name, owner }: { name: string; owner: OwnerRef }) => request<Cluster>(`${clusterPath(name)}/owner`, { method: 'PUT', json: owner }),
    onSuccess: (c) => {
      qc.setQueryData(qk.cluster(c.name), c);
      for (const queryKey of [qk.timeline(c.name), qk.clusters, qk.profiles, qk.teams, qk.robots, qk.people]) void qc.invalidateQueries({ queryKey });
    },
  });
}

const robotPath = (r: { team: string; name: string }) => `${API}/robots/${encodeURIComponent(r.team)}/${encodeURIComponent(r.name)}`;
export const robotTokensPath = (r: { team: string; name: string }) => `${robotPath(r)}/tokens`;

export function useRobots(enabled = true) {
  return useQuery({ queryKey: qk.robots, queryFn: () => request<RobotList>(`${API}/robots`), enabled, staleTime: 0 });
}

export function useCreateRobot() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (body: CreateRobot) => request<Robot>(`${API}/robots`, { method: 'POST', json: body }),
    onSuccess: () => qc.invalidateQueries({ queryKey: qk.robots }),
  });
}

export function useDeleteRobot() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (r: Robot) => request<undefined>(robotPath(r), { method: 'DELETE' }),
    onSuccess: () => qc.invalidateQueries({ queryKey: qk.robots }),
  });
}

export function usePeople(enabled = true) {
  return useQuery({ queryKey: qk.people, queryFn: () => request<PersonList>(`${API}/people`), enabled, staleTime: 0 });
}

export function useEndAccess() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (name: string) => request<EndedAccess>(`${API}/people/${encodeURIComponent(name)}/access`, { method: 'DELETE' }),
    onSettled: () => Promise.all([qk.people, qk.tokens, qk.robots].map((queryKey) => qc.invalidateQueries({ queryKey }))),
  });
}

const person = (name: string) => `${API}/people/${encodeURIComponent(name)}`;

/** A change of an account. It can also end sessions and tokens. */
function useAccount<T, V>(mutationFn: (v: V) => Promise<T>) {
  const qc = useQueryClient();
  return useMutation({ mutationFn, gcTime: 0, onSettled: () => Promise.all([qk.people, qk.tokens, qk.robots].map((queryKey) => qc.invalidateQueries({ queryKey }))) });
}

export const useAddPerson = () => useAccount((body: CreatePerson) => request<OneTimePassword>(`${API}/people`, { method: 'POST', json: body }));
export const useResetPassword = () => useAccount((name: string) => request<OneTimePassword>(`${person(name)}/password`, { method: 'POST' }));
export const useSetGroups = () => useAccount(({ name, groups }: { name: string; groups: string[] }) => request<undefined>(`${person(name)}/groups`, { method: 'PUT', json: { groups } }));
export const useDisableAccount = () => useAccount((name: string) => request<EndedAccess>(`${person(name)}/disable`, { method: 'POST' }));
export const useEnableAccount = () => useAccount((name: string) => request<undefined>(`${person(name)}/enable`, { method: 'POST' }));

export function useUnlock() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (name: string) => request<undefined>(`${person(name)}/unlock`, { method: 'POST' }),
    onSettled: () => Promise.all([qk.people, ['blocked']].map((queryKey) => qc.invalidateQueries({ queryKey }))),
  });
}

/** The people of a team whom the caller may unlock. */
export function useBlockedSignIns(team: string) {
  return useQuery({ queryKey: qk.blocked(team), queryFn: () => request<BlockedPeople>(`${API}/teams/${encodeURIComponent(team)}/blocked-sign-ins`), staleTime: 0 });
}

export function useLocalSignIn() {
  return useMutation({ mutationFn: (body: SignIn) => request<undefined>(`${API}/sign-in`, { method: 'POST', json: body }), gcTime: 0 });
}

export function useChangePassword() {
  return useMutation({ mutationFn: (body: ChangePassword) => request<undefined>(`${API}/password`, { method: 'POST', json: body }), gcTime: 0 });
}

export function useReleaseName() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (name: string) => request<undefined>(`${API}/people/${encodeURIComponent(name)}/account`, { method: 'DELETE' }),
    onSettled: () => Promise.all([qk.people, qk.tokens].map((queryKey) => qc.invalidateQueries({ queryKey }))),
  });
}

export function useReservedNames(enabled = true) {
  return useQuery({ queryKey: qk.names, queryFn: () => request<ReservedNameList>(`${API}/names`), enabled, staleTime: 0 });
}

export function useFreeName() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (name: string) => request<undefined>(`${API}/names/${encodeURIComponent(name)}`, { method: 'DELETE' }),
    onSettled: () => qc.invalidateQueries({ queryKey: qk.names }),
  });
}

/** The file holds no secret, so it may stay in the query cache. */
export function useKubeconfig(name: string) {
  return useQuery({ queryKey: qk.kubeconfig(name), queryFn: () => request<Kubeconfig>(`${API}/clusters/${encodeURIComponent(name)}/kubeconfig`), staleTime: 0 });
}

export function useTokens() {
  return useQuery({ queryKey: qk.tokens, queryFn: () => request<TokenList>(`${API}/tokens`).then((r): Token[] => r.items), staleTime: 0 });
}

export function useRevokeToken() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (id: string) => request<undefined>(`${API}/tokens/${encodeURIComponent(id)}`, { method: 'DELETE' }),
    onSuccess: () => Promise.all([qk.tokens, qk.robots].map((queryKey) => qc.invalidateQueries({ queryKey }))),
  });
}

export function useRevokeAllTokens() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (owner: string) => request<RevokedTokens>(withQuery(`${API}/tokens`, { owner, kind: 'User' }), { method: 'DELETE' }),
    onSettled: () => qc.invalidateQueries({ queryKey: qk.tokens }),
  });
}

/** Neither is cached: a code works once. */
export function useFindLogin() {
  return useMutation({ gcTime: 0, mutationFn: (code: string) => request<PendingLogin>(`${API}/logins/find`, { method: 'POST', json: { code } }) });
}

export function useDecideLogin() {
  const qc = useQueryClient();
  return useMutation({
    gcTime: 0,
    mutationFn: (body: { code: string; confirm: boolean }) => request<undefined>(`${API}/logins/decide`, { method: 'POST', json: body }),
    onSettled: () => qc.invalidateQueries({ queryKey: qk.tokens }),
  });
}

export interface AuditFilters {
  action: string;
  principal: string;
  cluster: string;
  since: string;
  until: string;
}

export function useAudit(filters: AuditFilters) {
  return useInfiniteQuery({
    queryKey: qk.audit(filters),
    initialPageParam: undefined as number | undefined,
    queryFn: ({ pageParam }) => request<AuditList>(withQuery(`${API}/audit`, { ...filters, before: pageParam, limit: 50 })),
    getNextPageParam: (last) => last.nextBefore ?? undefined,
    staleTime: 0,
  });
}
