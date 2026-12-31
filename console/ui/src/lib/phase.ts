import type { ClusterUsage, HealthState } from '../api/types';

export interface PhaseSource {
  phase?: string | null;
  deleting: boolean;
  health?: { state: HealthState };
}

/** The state for a person. The phase stays Ready when the control plane goes away later, so the health comes before it. */
export function phaseOf(c: PhaseSource): string {
  if (c.deleting) return 'Deleting';
  if (c.phase === 'Blocked') return 'Blocked';
  if (c.health?.state === 'Broken') return 'Not working';
  if (c.health?.state === 'Updating') return 'Updating';
  return c.phase || 'Pending';
}

export const usagePhase = (c: Pick<ClusterUsage, 'state' | 'health'>): PhaseSource => ({ phase: c.state, deleting: c.state === 'Deleting', health: { state: c.health } });

/** Something is wrong, whoever has to act. */
export const outOfOrder = (c: PhaseSource) => !c.deleting && (c.phase === 'Blocked' || c.health?.state === 'Broken' || c.health?.state === 'Attention');

export function inTransition(c: PhaseSource): boolean {
  return ['Pending', 'Provisioning', 'Updating', 'Deleting'].includes(phaseOf(c));
}

export const FAST_MS = 3000;
export const SLOW_MS = 15_000;

/** How often to read cluster state again. */
export function pollInterval(clusters: readonly PhaseSource[]): number {
  return clusters.some(inTransition) ? FAST_MS : SLOW_MS;
}
