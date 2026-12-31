import { Group, Stack, Text } from '@mantine/core';
import { IconAlertTriangle, IconCircleCheck, IconCircleX, IconInfoCircle, IconRefresh } from '@tabler/icons-react';
import type { Cluster, HealthNote, HealthState } from '../api/types';
import { whoText } from '../lib/attention';
import { formatDateTime, formatRelative } from '../lib/format';
import { AskAdministrator } from './Support';

const TITLE: Record<HealthState, string> = {
  Ok: 'In order',
  Starting: 'Starting',
  Updating: 'Being updated',
  Attention: 'Needs attention',
  Broken: 'Does not work as it should',
  Deleting: 'Being deleted',
};

function Sign({ state, size }: { state: HealthState; size: number }) {
  const props = { size, 'aria-hidden': true, style: { flexShrink: 0 } } as const;
  if (state === 'Broken') return <IconCircleX {...props} color="var(--fh-semantic-danger-fg)" />;
  if (state === 'Attention') return <IconAlertTriangle {...props} color="var(--fh-semantic-warning-fg)" />;
  if (state === 'Ok') return <IconCircleCheck {...props} color="var(--fh-semantic-success-fg)" />;
  if (state === 'Updating' || state === 'Starting') return <IconRefresh {...props} />;
  return <IconInfoCircle {...props} />;
}

function Note({ note, cluster, administrator }: { note: HealthNote; cluster: Cluster; administrator: boolean }) {
  const who = whoText(note.who, cluster, administrator);
  const message = cluster.conditions.find((c) => c.type === note.condition)?.message;
  return (
    <Stack component="li" gap={4} className="fc-line fc-break" data-testid="health-note">
      <Text size="sm" fw={700}>
        {note.summary}
      </Text>
      <Text size="sm">{note.advice}</Text>
      <Group gap="xs">
        {who && (
          <Text size="xs">
            Who acts: <b>{who}</b>
          </Text>
        )}
        {note.since && (
          <Text size="xs" c="dimmed" title={formatDateTime(note.since)}>
            since {formatRelative(note.since)}
          </Text>
        )}
      </Group>
      {message && (
        <Text size="xs" c="dimmed">
          Message of the host: {message}
        </Text>
      )}
    </Stack>
  );
}

/** What the conditions mean, in plain words. The conditions themselves stay under the raw details. */
export function Health({ cluster, administrator }: { cluster: Cluster; administrator: boolean }) {
  const { state, notes } = cluster.health;
  const asks = !administrator && notes.some((n) => n.who === 'Administrator');
  return (
    <Stack gap="sm">
      <Group gap="xs" wrap="nowrap">
        <Sign state={state} size={22} />
        <Text fw={700} data-testid="health-state">
          {TITLE[state]}
        </Text>
      </Group>
      {state === 'Ok' && notes.length === 0 && <Text size="sm">The control plane answers, and the host reports no problem.</Text>}
      {notes.length > 0 && (
        <ul className="fc-cards">
          {notes.map((n) => (
            <Note key={`${n.condition ?? ''}${n.summary}`} note={n} cluster={cluster} administrator={administrator} />
          ))}
        </ul>
      )}
      {asks && <AskAdministrator>To ask for help, name the cluster {cluster.name} and the message above.</AskAdministrator>}
    </Stack>
  );
}
