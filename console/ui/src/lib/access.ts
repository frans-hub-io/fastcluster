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

/** A lead manages the robots of their teams, an administrator those of every team. */
export function managesRobots(me: Me | null | undefined): boolean {
  return anywhere(me, 'teams:lead') || (me?.permissions.global.includes('clusters:admin') ?? false);
}

export function managesNames(me: Me | null | undefined): boolean {
  return me?.permissions.global.includes('clusters:admin') ?? false;
}

export function managesPeople(me: Me | null | undefined): boolean {
  return ['tokens:admin', 'clusters:admin'].every((p) => me?.permissions.global.includes(p));
}
