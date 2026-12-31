import { Button, Card, Group, Stack, Text } from '@mantine/core';
import { IconAlertTriangle, IconCalendarPlus, IconClockCheck, IconInfoCircle, IconKey, IconRefresh, IconTrash, IconUsersGroup } from '@tabler/icons-react';
import { useState, type ReactNode } from 'react';
import { useTimeline } from '../api/hooks';
import type { Cluster, Timeline as Data, TimelineEntry } from '../api/types';
import { formatDateTime, formatRelative } from '../lib/format';
import { QueryState } from './QueryState';

const ICON: Record<TimelineEntry['kind'], ReactNode> = {
  Created: <IconCalendarPlus size={18} />,
  Kept: <IconClockCheck size={18} />,
  OwnerChanged: <IconUsersGroup size={18} />,
  CredentialIssued: <IconKey size={18} />,
  DeletionRequested: <IconTrash size={18} />,
  ControlPlaneCurrent: <IconRefresh size={18} />,
  Event: <IconInfoCircle size={18} />,
  Other: <IconInfoCircle size={18} />,
};

/** Reasons that the operator writes, in words. Another one stays as it is. */
const EVENTS: Record<string, string> = {
  Available: 'Ready',
  ControlPlaneNotReady: 'The control plane does not answer',
  ReconcileFailed: 'The host could not bring the cluster into order',
  NamespaceRetained: 'Blocked by kept volumes',
  NamespaceForeign: 'Blocked, because the name is in use on the host',
  Expiring: 'The end comes near',
  Expired: 'The lifetime is over',
};

function title(e: TimelineEntry): string {
  switch (e.kind) {
    case 'Created':
      return 'Created';
    case 'Kept':
      return 'Kept';
    case 'OwnerChanged':
      if (e.toKind === 'Team') return `Given to the team ${e.toName ?? ''}`.trim();
      if (e.toKind === 'Robot') return `Given to ${e.toName ? `the robot ${e.toName}` : 'a robot of the team'}`;
      return `Given to ${e.toName ?? 'another person'}`;
    case 'CredentialIssued':
      return 'Credential for kubectl issued';
    case 'DeletionRequested':
      return 'Deletion requested';
    case 'ControlPlaneCurrent':
      return 'Control plane updated';
    case 'Event':
      return EVENTS[e.reason ?? ''] ?? e.reason ?? 'Event';
    case 'Other':
      return e.reason ?? 'Event';
  }
}

/** Nobody is named without the right to read the audit log; a creation with kubectl has no record at all. */
function actor(e: TimelineEntry): string {
  if (e.you) return ' by you';
  if (e.by) return ` by ${e.by}`;
  return ['Kept', 'OwnerChanged', 'DeletionRequested'].includes(e.kind) ? ' by somebody else' : '';
}

function Entry({ entry }: { entry: TimelineEntry }) {
  return (
    <Group component="li" gap="sm" wrap="nowrap" align="flex-start" className="fc-line" data-testid="timeline-entry">
      <span className="fc-dimmed fc-entry-sign" aria-hidden="true">
        {entry.warning ? <IconAlertTriangle size={18} color="var(--fh-semantic-warning-fg)" /> : ICON[entry.kind]}
      </span>
      <div className="fc-break">
        <Text size="sm">
          {entry.warning && 'Warning: '}
          <b>{title(entry)}</b>
          {actor(entry)}
          {entry.count > 1 && `, ${String(entry.count)} times`}
        </Text>
        {entry.message && <Text size="sm">{entry.message}</Text>}
        <Text size="xs" c="dimmed">
          {formatDateTime(entry.at)} ({formatRelative(entry.at)})
        </Text>
      </div>
    </Group>
  );
}

const SHOWN = 8;

function List({ data, auditor }: { data: Data; auditor: boolean }) {
  const [all, setAll] = useState(false);
  const rows = all ? data.items : data.items.slice(0, SHOWN);
  return (
    <Card withBorder padding="md">
      <Stack gap="sm">
        <ol className="fc-cards" aria-label="Timeline">
          {rows.map((e, i) => (
            <Entry key={`${e.kind}${e.at}${String(i)}`} entry={e} />
          ))}
        </ol>
        {data.items.length > SHOWN && (
          <Button variant="default" onClick={() => setAll(!all)} aria-expanded={all} w={{ base: '100%', xs: 'auto' }} style={{ alignSelf: 'flex-start' }}>
            {all ? 'Show fewer' : `Show all ${String(data.items.length)}`}
          </Button>
        )}
        <Text size="xs" c="dimmed">
          {data.eventsMissing && 'The host did not give its events. '}
          {data.more && 'Older entries are left out. '}
          The host keeps its own events for about an hour.{!auditor && ' You see your own credentials, not those of others.'}
        </Text>
      </Stack>
    </Card>
  );
}

export function Timeline({ cluster, interval, auditor }: { cluster: Cluster; interval: number; auditor: boolean }) {
  const timeline = useTimeline(cluster.name, interval);
  return <QueryState query={timeline}>{() => timeline.data && <List data={timeline.data} auditor={auditor} />}</QueryState>;
}
