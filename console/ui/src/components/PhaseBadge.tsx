import { Badge } from '@mantine/core';
import { phaseOf, type PhaseSource } from '../lib/phase';

const COLOR: Record<string, string> = { Ready: 'green', Provisioning: 'blue', Pending: 'blue', Blocked: 'red', Deleting: 'orange' };

export function PhaseBadge({ cluster }: { cluster: PhaseSource }) {
  const phase = phaseOf(cluster);
  return (
    <Badge variant="light" color={COLOR[phase] ?? 'gray'} size="lg" tt="none" data-testid="phase">
      {phase}
    </Badge>
  );
}
