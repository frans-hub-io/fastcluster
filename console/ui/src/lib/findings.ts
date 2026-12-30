import type { ClusterUsage, SubjectUsage, UsageReport } from '../api/types';
import { severity } from './budget';

const DAY = 86_400_000;

export const CLUSTER_LISTS = {
  blocked: { title: 'Blocked', none: 'No cluster is blocked.' },
  expiring: { title: 'Expiring in 24 hours', none: 'No cluster ends soon.' },
  idle: { title: 'No Pod for 7 days', none: 'Every cluster is in use.' },
} as const;

export type ClusterListName = keyof typeof CLUSTER_LISTS;

export const isClusterList = (v: string | null): v is ClusterListName => v !== null && Object.hasOwn(CLUSTER_LISTS, v);

const at = (v: string | null | undefined) => (v ? Date.parse(v) : Number.NaN);

export function clustersIn(name: ClusterListName, report: UsageReport, now: number): ClusterUsage[] {
  const all = report.clusters;
  switch (name) {
    case 'blocked':
      return all.filter((c) => c.state === 'Blocked');
    case 'expiring':
      return all.filter((c) => at(c.expiresAt) - now < DAY && c.state !== 'Deleting').sort((a, b) => at(a.expiresAt) - at(b.expiresAt));
    case 'idle':
      return all.filter((c) => now - at(c.idleSince) >= 7 * DAY).sort((a, b) => at(a.idleSince) - at(b.idleSince));
  }
}

export const atRisk = (s: SubjectUsage) => severity(s.quota.share) !== 'ok';
