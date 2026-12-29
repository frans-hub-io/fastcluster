export interface PhaseSource {
  phase?: string | null;
  deleting: boolean;
}

export function phaseOf(c: PhaseSource): string {
  if (c.deleting) return 'Deleting';
  return c.phase || 'Pending';
}

export function inTransition(c: PhaseSource): boolean {
  return ['Pending', 'Provisioning', 'Deleting'].includes(phaseOf(c));
}

export const FAST_MS = 3000;
export const SLOW_MS = 15_000;

/** How often to read cluster state again. */
export function pollInterval(clusters: readonly PhaseSource[]): number {
  return clusters.some(inTransition) ? FAST_MS : SLOW_MS;
}
