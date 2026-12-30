import { ErrorState, useCan } from '@franshub/ui-shell';
import { Anchor, Card, Group, SimpleGrid, Stack, Text, Title } from '@mantine/core';
import type { ReactNode } from 'react';
import { Link } from 'react-router';
import { useUsage } from '../api/hooks';
import type { ClusterUsage, UsageReport } from '../api/types';
import { PageHeader } from '../components/PageHeader';
import { PhaseBadge } from '../components/PhaseBadge';
import { QueryState, StaleAlert } from '../components/QueryState';
import { ShareBadge } from '../components/Quota';
import { atRisk, CLUSTER_LISTS, clustersIn, type ClusterListName } from '../lib/findings';
import { formatRelative, ownerText } from '../lib/format';

const MAX_ROWS = 10;

function byState(report: UsageReport): [string, number][] {
  const states = new Map<string, number>();
  for (const c of report.clusters) states.set(c.state, (states.get(c.state) ?? 0) + 1);
  return [...states].sort((a, b) => b[1] - a[1] || a[0].localeCompare(b[0]));
}

function Finding<T>({ title, none, rows, rowKey, render, list }: { title: string; none: string; rows: T[]; rowKey: (row: T) => string; render: (row: T) => ReactNode; list: string }) {
  return (
    <Card withBorder padding="md" component="section" data-testid={list}>
      <Group justify="space-between" mb="xs" wrap="nowrap">
        <Title order={2} fz={16}>
          {title}
        </Title>
        <Text fw={700} size="xl">
          {rows.length}
        </Text>
      </Group>
      {rows.length === 0 ? (
        <Text size="sm" c="dimmed">
          {none}
        </Text>
      ) : (
        <Stack gap={4} component="ul" className="fc-cards">
          {rows.slice(0, MAX_ROWS).map((r) => (
            <Group key={rowKey(r)} component="li" justify="space-between" gap="xs">
              {render(r)}
            </Group>
          ))}
          {rows.length > MAX_ROWS && (
            <li>
              <Anchor component={Link} to={`/usage?scope=all&show=${list}`} size="sm" className="fc-touch-link" aria-label={`and ${String(rows.length - MAX_ROWS)} more: ${title}`}>
                and {rows.length - MAX_ROWS} more
              </Anchor>
            </li>
          )}
        </Stack>
      )}
    </Card>
  );
}

function ClusterLine({ cluster, note }: { cluster: ClusterUsage; note: ReactNode }) {
  return (
    <>
      <div className="fc-break">
        {cluster.open ? (
          <Anchor component={Link} to={`/clusters/${encodeURIComponent(cluster.name)}`} fw={700} className="fc-touch-link">
            {cluster.name}
          </Anchor>
        ) : (
          <b>{cluster.name}</b>
        )}
        <Text size="xs" c="dimmed">
          {ownerText(cluster)}
          {cluster.team && ` · ${cluster.team}`}
        </Text>
      </div>
      <Text size="sm" component="div">
        {note}
      </Text>
    </>
  );
}

function Body({ report, now }: { report: UsageReport; now: number }) {
  const states = byState(report);
  const clusters = (list: ClusterListName, note: (c: ClusterUsage) => ReactNode) => (
    <Finding {...CLUSTER_LISTS[list]} list={list} rows={clustersIn(list, report, now)} rowKey={(c) => c.name} render={(c) => <ClusterLine cluster={c} note={note(c)} />} />
  );
  return (
    <Stack gap="md">
      <StaleAlert since={report.staleSince} />
      <Card withBorder padding="md" component="section" data-testid="states">
        <Title order={2} fz={16} mb="xs">
          Clusters by state
        </Title>
        {states.length === 0 ? (
          <Text size="sm" c="dimmed">
            No clusters.
          </Text>
        ) : (
          <Group gap="lg">
            {states.map(([state, n]) => (
              <Group key={state} gap="xs">
                <Text fw={700} size="xl">
                  {n}
                </Text>
                <PhaseBadge cluster={{ phase: state, deleting: state === 'Deleting' }} />
              </Group>
            ))}
          </Group>
        )}
      </Card>
      <SimpleGrid cols={{ base: 1, md: 2 }} spacing="md">
        <Finding
          title="Quotas from 80 %"
          list="quotas"
          none="No person and no team is near a limit."
          rows={(report.subjects ?? []).filter(atRisk).sort((a, b) => b.quota.share - a.quota.share)}
          rowKey={(s) => `${s.kind}:${s.name}`}
          render={(s) => (
            <>
              <div className="fc-break">
                <Anchor component={Link} to={`/usage?scope=${encodeURIComponent(`${s.kind}:${s.name}`)}`} fw={700} className="fc-touch-link">
                  {s.name}
                </Anchor>
                <Text size="xs" c="dimmed">
                  {s.kind === 'team' ? 'Team' : 'Person'}
                </Text>
              </div>
              <ShareBadge share={s.quota.share} of={s.quota.shareOf} />
            </>
          )}
        />
        {clusters('blocked', (c) => (
          <PhaseBadge cluster={{ phase: c.state, deleting: false }} />
        ))}
        {clusters('expiring', (c) => formatRelative(c.expiresAt, now))}
        {clusters('idle', (c) => `last Pod ${formatRelative(c.idleSince, now)}`)}
      </SimpleGrid>
    </Stack>
  );
}

export default function OverviewPage() {
  const allowed = useCan('usage:read');
  const usage = useUsage('all', allowed);
  return (
    <>
      <PageHeader title="Overview" subtitle="What needs attention in the whole installation." />
      {allowed ? (
        <QueryState query={usage}>{() => (usage.data ? <Body report={usage.data} now={usage.dataUpdatedAt} /> : null)}</QueryState>
      ) : (
        <ErrorState title="Access denied" message="Your role does not include usage:read for the whole installation." />
      )}
    </>
  );
}
