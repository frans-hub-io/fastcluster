import { Badge } from '@mantine/core';
import { IconAlertTriangle } from '@tabler/icons-react';
import { phaseOf, type PhaseSource } from '../lib/phase';

const COLOR: Record<string, string> = { Ready: 'green', Provisioning: 'blue', Pending: 'blue', Updating: 'blue', Blocked: 'red', 'Not working': 'red', Deleting: 'orange' };

/** A cluster that runs but has a problem keeps its state and gets a sign. */
export function PhaseBadge({ cluster }: { cluster: PhaseSource }) {
  const phase = phaseOf(cluster);
  const attention = !cluster.deleting && phase !== 'Blocked' && cluster.health?.state === 'Attention';
  return (
    <Badge variant="light" color={attention ? 'yellow' : (COLOR[phase] ?? 'gray')} size="lg" tt="none" data-testid="phase" leftSection={attention ? <IconAlertTriangle size={14} role="img" aria-hidden={false} aria-label="Needs attention" /> : undefined}>
      {phase}
    </Badge>
  );
}
