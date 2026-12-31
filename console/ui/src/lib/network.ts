import type { EgressRange, Profile } from '../api/types';

/** What the Pods of a cluster of this profile reach outside it, in one sentence. */
export function networkText({ egress }: Pick<Profile, 'egress'>): string {
  const n = egress.allow.length;
  const ranges = n === 1 ? '1 address range' : `${String(n)} address ranges`;
  if (egress.internet) return n ? `Pods reach the internet and ${ranges} of other networks.` : 'Pods reach the internet, but no private network.';
  return n ? `Pods reach only ${ranges} outside the cluster, not the internet.` : 'Pods reach nothing outside the cluster.';
}

export function addressText({ routing }: Pick<Profile, 'routing'>): string {
  return routing.gateway === 'Shared' ? 'Applications can have a web address.' : 'Applications have no address outside the cluster.';
}

export function rangeText({ cidr, ports }: EgressRange): string {
  if (!ports.length) return `${cidr}, every port`;
  return `${cidr}, ${ports.map((p) => `${p.protocol} ${String(p.port)}${p.endPort ? `–${String(p.endPort)}` : ''}`).join(', ')}`;
}
