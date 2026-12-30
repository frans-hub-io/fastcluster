import { useMe, type Me } from '@franshub/ui-shell';

/** True when the caller holds `perm` globally or in at least one team. The server decides on every request. */
export function anywhere(me: Me | null | undefined, perm: string): boolean {
  if (!me) return false;
  const p = me.permissions;
  return p.global.includes(perm) || p.allScopes.includes(perm) || Object.values(p.scopes).some((list) => list.includes(perm));
}

export function useAnywhere(perm: string): boolean {
  return anywhere(useMe().me, perm);
}
