import type { LimitedResource, Profile, Quota, Totals } from '../api/types';
import { parseMilli } from './quantity';

export const RESOURCES = [
  ['cpu', 'CPU'],
  ['memory', 'memory'],
  ['storage', 'storage'],
] as const;

/** Why a profile does not fit into what the server says is left; empty when it fits. The server decides on create. */
export function blockers(profile: Profile, remaining: Totals, team?: string): string[] {
  const out: string[] = [];
  if (remaining.clusters < 1) out.push(team ? `The team ${team} has no cluster left.` : 'You have no cluster left.');
  for (const [key, label] of RESOURCES) {
    const need = parseMilli(profile.budget[key]);
    const left = parseMilli(remaining[key]);
    if (need !== null && left !== null && need > left) {
      out.push(team ? `Needs ${profile.budget[key]} ${label}; the team ${team} has ${remaining[key]} left.` : `Needs ${profile.budget[key]} ${label}; ${remaining[key]} left.`);
    }
  }
  return out;
}

export type Severity = 'ok' | 'warning' | 'critical';

export function severity(share: number): Severity {
  if (share >= 95) return 'critical';
  return share >= 80 ? 'warning' : 'ok';
}

/** A count in thousandths as a CPU quantity. */
export function cpuText(milli: bigint): string {
  return milli % 1000n === 0n ? String(milli / 1000n) : `${String(milli)}m`;
}

/** Bytes in thousandths as the largest binary unit that divides them. */
export function bytesText(milli: bigint): string {
  let n = milli / 1000n;
  if (n === 0n) return '0';
  const units = ['', 'Ki', 'Mi', 'Gi', 'Ti', 'Pi'];
  let i = 0;
  while (n % 1024n === 0n && i < units.length - 1) {
    n /= 1024n;
    i++;
  }
  return `${String(n)}${units[i] ?? ''}`;
}

/** What a quota has left before and after one more cluster of a profile. */
export function after(quota: Pick<Quota, 'limit' | 'granted'>, profile: Profile): { key: string; label: string; before: string; after: string; fits: boolean }[] {
  const clusters = quota.limit.clusters - quota.granted.clusters;
  const rows = [{ key: 'clusters', label: 'Clusters', before: String(Math.max(0, clusters)), after: clusters > 0 ? String(clusters - 1) : 'exceeded', fits: clusters > 0 }];
  for (const [key, label] of RESOURCES) {
    const text = key === 'cpu' ? cpuText : bytesText;
    const left = (parseMilli(quota.limit[key]) ?? 0n) - (parseMilli(quota.granted[key]) ?? 0n);
    const next = left - (parseMilli(profile.budget[key]) ?? 0n);
    rows.push({ key, label: label.charAt(0).toUpperCase() + label.slice(1), before: text(left > 0n ? left : 0n), after: next >= 0n ? text(next) : 'exceeded', fits: next >= 0n });
  }
  return rows;
}

const RESOURCE_TEXT: Record<LimitedResource, string> = { clusters: 'clusters', cpu: 'CPU', memory: 'memory', storage: 'storage' };

/** A share with the resource it is about, such as `62.5 % storage`. */
export const shareText = (share: number, of?: LimitedResource | null) => `${String(Math.round(share * 10) / 10)} %${of ? ` ${RESOURCE_TEXT[of]}` : ''}`;
