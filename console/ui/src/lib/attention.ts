import type { Cluster, LimitedResource, WhoActs } from '../api/types';
import { RESOURCES, shareText } from './budget';
import { percent } from './quantity';

/** The highest share of the budget that Pods and volumes take; `null` when the cluster reports nothing. */
export function usedShare(c: Cluster): { share: number; of: LimitedResource | null } | null {
  if (!c.used) return null;
  let highest: { share: number; of: LimitedResource | null } = { share: 0, of: null };
  for (const [key] of RESOURCES) {
    const share = percent(c.used[key], c.budget[key]);
    if (share !== null && share > highest.share) highest = { share, of: key };
  }
  return highest;
}

export const NEARLY_FULL = 90;

export interface Reason {
  kind: 'health' | 'ends' | 'full';
  text: string;
  who: WhoActs;
}

export interface Attention {
  cluster: Cluster;
  rank: number;
  reasons: Reason[];
}

const RANK: Partial<Record<Cluster['health']['state'], number>> = { Broken: 0, Attention: 2, Updating: 4 };

/** Everything about a cluster that somebody has to know now; `null` when there is nothing. */
export function attentionOf(c: Cluster): Attention | null {
  if (c.deleting) return null;
  const reasons: (Reason & { rank: number })[] = [];
  for (const n of c.health.notes) {
    const rank = RANK[n.state];
    if (rank !== undefined) reasons.push({ kind: 'health', text: n.summary, who: n.who, rank });
  }
  if (c.expiring) {
    const idle = c.expiryReason === 'Idle';
    reasons.push({ kind: 'ends', text: idle ? 'nobody uses it.' : 'it reaches its greatest age. Nothing moves that end, so copy what you need.', who: 'You', rank: 1 });
  }
  const used = usedShare(c);
  if (used && used.share >= NEARLY_FULL) reasons.push({ kind: 'full', text: `Nearly full: ${shareText(used.share, used.of)}. New Pods or volumes can be refused.`, who: 'You', rank: 3 });
  if (reasons.length === 0) return null;
  reasons.sort((a, b) => a.rank - b.rank);
  return { cluster: c, rank: reasons[0]?.rank ?? 9, reasons };
}

const end = (c: Cluster) => (c.expiresAt ? Date.parse(c.expiresAt) : Infinity);

export function attention(clusters: readonly Cluster[]): Attention[] {
  return clusters
    .map(attentionOf)
    .filter((a) => a !== null)
    .sort((a, b) => a.rank - b.rank || end(a.cluster) - end(b.cluster) || a.cluster.name.localeCompare(b.cluster.name));
}

/** Who has to act, for the person who reads it. */
export function whoText(who: WhoActs, c: Pick<Cluster, 'own' | 'ownerKind'>, administrator: boolean): string | null {
  if (who === 'Nobody') return null;
  if (who === 'Administrator') return administrator ? 'You, as an administrator' : 'Your administrator';
  return c.own || c.ownerKind === 'Team' ? 'You' : 'Its owner';
}
