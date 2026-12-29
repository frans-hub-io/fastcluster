import type { Profile, ProfileList } from '../api/types';
import { parseMilli } from './quantity';

const RESOURCES = [
  ['cpu', 'CPU'],
  ['memory', 'memory'],
  ['storage', 'storage'],
] as const;

/** Why a profile does not fit into what the server says is left; empty when it fits. The server decides on create. */
export function blockers(profile: Profile, list: Pick<ProfileList, 'remaining'>): string[] {
  const out: string[] = [];
  if (list.remaining.clusters < 1) out.push('You have no cluster left. Delete one first.');
  for (const [key, label] of RESOURCES) {
    const need = parseMilli(profile.budget[key]);
    const left = parseMilli(list.remaining[key]);
    if (need !== null && left !== null && need > left) out.push(`Needs ${profile.budget[key]} ${label}; ${list.remaining[key]} left.`);
  }
  return out;
}
