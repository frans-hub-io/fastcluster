import { ErrorState, useCan } from '@franshub/ui-shell';
import { Anchor, Card, Group, SimpleGrid, Stack, Text, Title } from '@mantine/core';
import type { ReactNode } from 'react';
import { Link } from 'react-router';
import { useClusters, useUsage } from '../api/hooks';
import type { ClusterUsage, UsageReport } from '../api/types';
import { PageHeader } from '../components/PageHeader';
import { PhaseBadge } from '../components/PhaseBadge';
import { QueryState, StaleAlert } from '../components/QueryState';
import { ShareBadge, UsedOf } from '../components/Quota';
import { Records, type Column } from '../components/Records';
import { atRisk, CLUSTER_LISTS, clustersIn, type ClusterListName } from '../lib/findings';
import { groups, states, unused, type FleetGroup } from '../lib/fleet';
import { formatRelative, ownerText } from '../lib/format';
import { NO_PROFILE, NO_TEAM } from '../lib/names';
import { usagePhase } from '../lib/phase';
import { percent, ratio, readable } from '../lib/quantity';

const MAX_ROWS = 10;
const UNUSED_ROWS = 5;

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

function ClusterLine({ cluster, note, summary }: { cluster: ClusterUsage; note: ReactNode; summary?: string | undefined }) {
  return (
    <>
      <div className="fc-header-text fc-break">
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
        {summary && <Text size="sm">{summary}</Text>}
      </div>
      <Text size="sm" component="div">
        {note}
      </Text>
    </>
  );
}

function groupColumns(of: 'team' | 'profile', linked: boolean): Column<FleetGroup>[] {
  const none = of === 'team' ? 'No team' : 'Other settings';
  return [
    {
      label: of === 'team' ? 'Team' : 'Profile',
      plain: true,
      render: (g) =>
        linked ? (
          <Anchor component={Link} to={`/?${of}=${encodeURIComponent(g.name ?? (of === 'team' ? NO_TEAM : NO_PROFILE))}`} fw={700} className="fc-touch-link">
            {g.name ?? none}
          </Anchor>
        ) : (
          <b>{g.name ?? none}</b>
        ),
    },
    { label: 'Clusters', render: (g) => g.clusters },
    { label: 'Not in order', render: (g) => g.outOfOrder || '—' },
    { label: 'CPU used of granted', render: (g) => <UsedOf used={g.used.cpu} granted={g.granted.cpu} label="CPU" /> },
    { label: 'Memory used of granted', render: (g) => <UsedOf used={g.used.memory} granted={g.granted.memory} label="Memory" /> },
  ];
}

function Section({ title, children }: { title: string; children: ReactNode }) {
  return (
    <Stack gap="xs" component="section">
      <Title order={2} fz={18}>
        {title}
      </Title>
      {children}
    </Stack>
  );
}

/** Budgets are promises, so more can be granted than the nodes have. The numbers say how far that goes. */
function Host({ report }: { report: UsageReport }) {
  const { host, granted, used } = report;
  if (!host) return null;
  return (
    <Card withBorder padding="md" component="section" data-testid="capacity">
      <Title order={2} fz={16} mb="xs">
        Budgets and the host
      </Title>
      <SimpleGrid cols={{ base: 1, sm: 2 }} spacing="md">
        {(
          [
            ['CPU', granted.cpu, used.cpu, host.cpu],
            ['Memory', granted.memory, used.memory, host.memory],
          ] as const
        ).map(([label, g, u, h]) => (
          <div key={label} className="fc-break">
            <Text size="sm">
              {label}: <b>{ratio(g, h)}</b> of the nodes granted
            </Text>
            <div className="fc-meter" aria-hidden="true">
              <div className="fc-meter-granted" style={{ width: `${String(percent(g, h) ?? 0)}%` }} />
              <div className="fc-meter-used" style={{ width: `${String(percent(u, h) ?? 0)}%` }} />
            </div>
            <Text size="xs" c="dimmed">
              {readable(g)} granted and {readable(u)} used of {readable(h)} allocatable
            </Text>
          </div>
        ))}
      </SimpleGrid>
      <Text size="xs" c="dimmed" mt="xs">
        {host.nodes} schedulable {host.nodes === 1 ? 'node' : 'nodes'}. Other workloads share them, so this is not free space.
      </Text>
    </Card>
  );
}

function Body({ report, now, administrator }: { report: UsageReport; now: number; administrator: boolean }) {
  // Only an administrator reads every cluster; the report alone has the state without the words.
  const all = useClusters(administrator).data?.items;
  const summaries = new Map(all?.map((c) => [c.name, c.health.notes[0]?.summary]));
  const byState = states(report.clusters);
  const spare = unused(report.clusters);
  const clusters = (list: ClusterListName, note: (c: ClusterUsage) => ReactNode, words = false) => (
    <Finding {...CLUSTER_LISTS[list]} list={list} rows={clustersIn(list, report, now)} rowKey={(c) => c.name} render={(c) => <ClusterLine cluster={c} note={note(c)} summary={words ? summaries.get(c.name) : undefined} />} />
  );
  return (
    <Stack gap="md">
      <StaleAlert since={report.staleSince} />
      <Card withBorder padding="md" component="section" data-testid="states">
        <Title order={2} fz={16} mb="xs">
          Clusters by state
        </Title>
        {byState.length === 0 ? (
          <Text size="sm" c="dimmed">
            No clusters.
          </Text>
        ) : (
          <Group gap="lg">
            {byState.map(([state, n]) => {
              const content = (
                <>
                  <Text fw={700} size="xl" component="span" c="var(--mantine-color-text)">
                    {n}
                  </Text>
                  <PhaseBadge cluster={{ phase: state, deleting: state === 'Deleting' }} />
                </>
              );
              return administrator ? (
                <Anchor key={state} component={Link} to={`/?state=${encodeURIComponent(state)}`} className="fc-touch-link fc-count">
                  {content}
                </Anchor>
              ) : (
                <Group key={state} gap="xs">
                  {content}
                </Group>
              );
            })}
          </Group>
        )}
      </Card>
      <div className="fc-answers">
        {clusters('disorder', (c) => <PhaseBadge cluster={usagePhase(c)} />, true)}
        {clusters('expiring', (c) => formatRelative(c.expiresAt, now))}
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
        {clusters('idle', (c) => `last Pod ${formatRelative(c.idleSince, now)}`)}
      </div>
      <Host report={report} />
      {report.clusters.length > 0 && (
        <>
          <Section title="By team">
            <Records label="Clusters by team" testId="by-team" columns={groupColumns('team', administrator)} rows={groups(report.clusters, 'team')} rowKey={(g) => g.name ?? ''} />
          </Section>
          <Section title="By profile">
            <Records label="Clusters by profile" testId="by-profile" columns={groupColumns('profile', administrator)} rows={groups(report.clusters, 'profile')} rowKey={(g) => g.name ?? ''} />
          </Section>
        </>
      )}
      {spare.length > 0 && (
        <Card withBorder padding="md" component="section" data-testid="unused">
          <Title order={2} fz={16}>
            Largest unused budgets
          </Title>
          <Text size="xs" c="dimmed" mb="xs">
            Granted, but not in the limits of running Pods or in requested storage now. It says nothing about yesterday.
          </Text>
          <ul className="fc-cards fc-lines">
            {spare.slice(0, UNUSED_ROWS).map(({ cluster, free }) => (
              <Group key={cluster.name} component="li" justify="space-between" gap="xs">
                <ClusterLine cluster={cluster} note={`${readable(free.cpu)} CPU · ${readable(free.memory)} memory · ${readable(free.storage)} storage unused`} />
              </Group>
            ))}
          </ul>
        </Card>
      )}
    </Stack>
  );
}

export default function OverviewPage() {
  const allowed = useCan('usage:read');
  const administrator = useCan('clusters:admin');
  const usage = useUsage('all', allowed);
  return (
    <>
      <PageHeader title="Overview" subtitle="What needs attention in the whole installation." />
      {allowed ? (
        <QueryState query={usage}>{() => (usage.data ? <Body report={usage.data} now={usage.dataUpdatedAt} administrator={administrator} /> : null)}</QueryState>
      ) : (
        <ErrorState title="Access denied" message="Your role does not include usage:read for the whole installation." />
      )}
    </>
  );
}
