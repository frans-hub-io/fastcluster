import type { ClusterUsage, Resources } from '../api/types';
import { bytesText, cpuText } from './budget';
import { outOfOrder, phaseOf, usagePhase } from './phase';
import { parseMilli } from './quantity';

const milli = (v: string) => parseMilli(v) ?? 0n;
const zero = () => ({ cpu: 0n, memory: 0n, storage: 0n });
type Sum = ReturnType<typeof zero>;
const KEYS = ['cpu', 'memory', 'storage'] as const;

function add(sum: Sum, r: Resources): void {
  for (const k of KEYS) sum[k] += milli(r[k]);
}
const text = (s: Sum): Resources => ({ cpu: cpuText(s.cpu), memory: bytesText(s.memory), storage: bytesText(s.storage) });

export interface FleetGroup {
  /** `null` for clusters without a team or with a profile that the console does not know. */
  name: string | null;
  clusters: number;
  outOfOrder: number;
  granted: Resources;
  used: Resources;
}

/** Clusters of the fleet by team or by profile, the largest group first. */
export function groups(clusters: readonly ClusterUsage[], of: 'team' | 'profile'): FleetGroup[] {
  const found = new Map<string | null, { clusters: number; bad: number; granted: Sum; used: Sum }>();
  for (const c of clusters) {
    const name = c[of] ?? null;
    const g = found.get(name) ?? { clusters: 0, bad: 0, granted: zero(), used: zero() };
    g.clusters++;
    if (outOfOrder(usagePhase(c))) g.bad++;
    add(g.granted, c.granted);
    add(g.used, c.used);
    found.set(name, g);
  }
  return [...found]
    .map(([name, g]) => ({ name, clusters: g.clusters, outOfOrder: g.bad, granted: text(g.granted), used: text(g.used) }))
    .sort((a, b) => b.clusters - a.clusters || (a.name ?? '~').localeCompare(b.name ?? '~'));
}

export function states(clusters: readonly ClusterUsage[]): [string, number][] {
  const found = new Map<string, number>();
  for (const c of clusters) {
    const state = phaseOf(usagePhase(c));
    found.set(state, (found.get(state) ?? 0) + 1);
  }
  return [...found].sort((a, b) => b[1] - a[1] || a[0].localeCompare(b[0]));
}

export interface Unused {
  cluster: ClusterUsage;
  free: Resources;
  weight: number;
}

/**
 * Clusters by the budget that nothing in them asks for. The order counts CPU and memory alike, each as a share of what
 * the whole fleet has granted.
 */
export function unused(clusters: readonly ClusterUsage[]): Unused[] {
  const total = zero();
  for (const c of clusters) add(total, c.granted);
  const share = (part: bigint, whole: bigint) => (whole > 0n ? Number((part * 10_000n) / whole) : 0);
  return clusters
    .filter((c) => c.state === 'Ready')
    .map((cluster) => {
      const free = zero();
      for (const k of KEYS) {
        const left = milli(cluster.granted[k]) - milli(cluster.used[k]);
        free[k] = left > 0n ? left : 0n;
      }
      return { cluster, free: text(free), weight: share(free.cpu, total.cpu) + share(free.memory, total.memory) };
    })
    .filter((u) => u.weight > 0)
    .sort((a, b) => b.weight - a.weight || a.cluster.name.localeCompare(b.cluster.name));
}
