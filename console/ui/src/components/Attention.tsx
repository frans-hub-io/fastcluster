import { Anchor, Button, Card, Group, Stack, Text, Title } from '@mantine/core';
import { IconAlertTriangle, IconCircleX, IconClockCheck, IconClockHour4, IconRefresh } from '@tabler/icons-react';
import { useState } from 'react';
import { Link } from 'react-router';
import { errorMessage } from '../api/client';
import { useKeepCluster } from '../api/hooks';
import type { Cluster } from '../api/types';
import { whoText, type Attention as Item, type Reason } from '../lib/attention';
import { formatDateTime, formatRelative, ownerText } from '../lib/format';

function Sign({ rank }: { rank: number }) {
  if (rank === 0) return <IconCircleX size={20} color="var(--fh-semantic-danger-fg)" aria-hidden />;
  if (rank === 1) return <IconClockHour4 size={20} color="var(--fh-semantic-warning-fg)" aria-hidden />;
  if (rank === 4) return <IconRefresh size={20} color="var(--mantine-color-dimmed)" aria-hidden />;
  return <IconAlertTriangle size={20} color="var(--fh-semantic-warning-fg)" aria-hidden />;
}

function Keep({ cluster }: { cluster: Cluster }) {
  const keep = useKeepCluster(cluster.name);
  return (
    <Stack gap={2}>
      <Button variant="default" leftSection={<IconClockCheck size={16} />} onClick={() => keep.mutate()} loading={keep.isPending} aria-label={`Keep ${cluster.name}`}>
        Keep
      </Button>
      {keep.isError && (
        <Text size="xs" role="alert" c="var(--fh-semantic-danger-fg)">
          {errorMessage(keep.error)}
        </Text>
      )}
    </Stack>
  );
}

function ReasonLine({ reason, cluster, administrator }: { reason: Reason; cluster: Cluster; administrator: boolean }) {
  const who = reason.kind === 'health' ? whoText(reason.who, cluster, administrator) : null;
  return (
    <Text size="sm" component="li" className="fc-break">
      {reason.kind === 'ends' && (
        <b title={formatDateTime(cluster.expiresAt)}>Ends {formatRelative(cluster.expiresAt)}: </b>
      )}
      {reason.text}
      {who && <span className="fc-dimmed"> Who acts: {who}.</span>}
    </Text>
  );
}

const SHOWN = 3;

/** What somebody has to know now, the worst first. */
export function AttentionList({ items, administrator, showOwner }: { items: Item[]; administrator: boolean; showOwner: boolean }) {
  const [all, setAll] = useState(false);
  if (items.length === 0) return null;
  const rows = all ? items : items.slice(0, SHOWN);
  return (
    <Card withBorder padding="md" component="section" aria-label="Needs attention" data-testid="attention">
      <Group justify="space-between" wrap="nowrap" mb="xs">
        <Title order={2} fz={16}>
          Needs attention
        </Title>
        <Text fw={700}>{items.length}</Text>
      </Group>
      <ul className="fc-cards fc-lines">
        {rows.map(({ cluster, rank, reasons }) => (
          <Group key={cluster.name} component="li" justify="space-between" align="flex-start" gap="xs" className="fc-line" data-testid="attention-row">
            <Group gap="xs" wrap="nowrap" align="flex-start" className="fc-header-text">
              <span className="fc-sign">
                <Sign rank={rank} />
              </span>
              <div className="fc-break">
                <Anchor component={Link} to={`/clusters/${encodeURIComponent(cluster.name)}`} fw={700} mr={8} className="fc-touch-link">
                  {cluster.name}
                </Anchor>
                {showOwner && !cluster.own && (
                  <Text size="xs" c="dimmed" component="span">
                    {ownerText(cluster)}
                  </Text>
                )}
                <ul className="fc-cards">
                  {reasons.map((r) => (
                    <ReasonLine key={r.text} reason={r} cluster={cluster} administrator={administrator} />
                  ))}
                </ul>
              </div>
            </Group>
            {cluster.expiring && cluster.expiryReason === 'Idle' && cluster.actions.keep && <Keep cluster={cluster} />}
          </Group>
        ))}
      </ul>
      {items.length > SHOWN && (
        <Button variant="subtle" onClick={() => setAll(!all)} aria-expanded={all} style={{ alignSelf: 'flex-start' }}>
          {all ? 'Show fewer' : `Show all ${String(items.length)}`}
        </Button>
      )}
    </Card>
  );
}
