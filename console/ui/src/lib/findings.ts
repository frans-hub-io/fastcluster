import type { ClusterUsage, SubjectUsage, UsageReport } from '../api/types';
import { severity } from './budget';
import { outOfOrder, usagePhase } from './phase';

const DAY = 86_400_000;

export const CLUSTER_LISTS = {
  disorder: { title: 'Not in order', none: 'Every cluster is in order.' },
  expiring: { title: 'Expiring in 24 hours', none: 'No cluster ends soon.' },
  idle: { title: 'No Pod for 7 days', none: 'Every cluster is in use.' },
} as const;

export type ClusterListName = keyof typeof CLUSTER_LISTS;

export const isClusterList = (v: string | null): v is ClusterListName => v !== null && Object.hasOwn(CLUSTER_LISTS, v);

const at = (v: string | null | undefined) => (v ? Date.parse(v) : Number.NaN);

export function clustersIn(name: ClusterListName, report: UsageReport, now: number): ClusterUsage[] {
  const all = report.clusters;
  switch (name) {
    case 'disorder':
      return all.filter((c) => outOfOrder(usagePhase(c))).sort((a, b) => Number(b.health === 'Broken') - Number(a.health === 'Broken') || a.name.localeCompare(b.name));
    case 'expiring':
      return all.filter((c) => at(c.expiresAt) - now < DAY && c.state !== 'Deleting').sort((a, b) => at(a.expiresAt) - at(b.expiresAt));
    case 'idle':
      return all.filter((c) => now - at(c.idleSince) >= 7 * DAY).sort((a, b) => at(a.idleSince) - at(b.idleSince));
  }
}

export const atRisk = (s: SubjectUsage) => severity(s.quota.share) !== 'ok';
