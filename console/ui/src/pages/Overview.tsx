import { ErrorState, useCan } from '@franshub/ui-shell';
import { Anchor, Card, Group, SimpleGrid, Stack, Text, Title } from '@mantine/core';
import type { ReactNode } from 'react';
import { Link } from 'react-router';
import { useUsage } from '../api/hooks';
import type { ClusterUsage, UsageReport } from '../api/types';
import { PageHeader } from '../components/PageHeader';
import { PhaseBadge } from '../components/PhaseBadge';
import { QueryState } from '../components/QueryState';
import { ShareBadge } from '../components/Quota';
import { severity } from '../lib/budget';
import { formatRelative, ownerText } from '../lib/format';

const DAY = 86_400_000;
const MAX_ROWS = 10;

function findings(report: UsageReport, now: number) {
  const states = new Map<string, number>();
  for (const c of report.clusters) states.set(c.state, (states.get(c.state) ?? 0) + 1);
  const at = (v: string | null | undefined) => (v ? Date.parse(v) : Number.NaN);
  return {
    states: [...states].sort((a, b) => b[1] - a[1] || a[0].localeCompare(b[0])),
    blocked: report.clusters.filter((c) => c.state === 'Blocked'),
    expiring: report.clusters.filter((c) => at(c.expiresAt) - now < DAY && c.state !== 'Deleting').sort((a, b) => at(a.expiresAt) - at(b.expiresAt)),
    idle: report.clusters.filter((c) => now - at(c.idleSince) >= 7 * DAY).sort((a, b) => at(a.idleSince) - at(b.idleSince)),
    quotas: (report.subjects ?? []).filter((s) => severity(s.quota.share) !== 'ok').sort((a, b) => b.quota.share - a.quota.share),
  };
}

function Finding<T>({ title, none, rows, rowKey, render, testId }: { title: string; none: string; rows: T[]; rowKey: (row: T) => string; render: (row: T) => ReactNode; testId: string }) {
  return (
    <Card withBorder padding="md" component="section" data-testid={testId}>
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
            <Text size="xs" c="dimmed" component="li">
              and {rows.length - MAX_ROWS} more
            </Text>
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
        <Anchor component={Link} to={`/clusters/${encodeURIComponent(cluster.name)}`} fw={700} className="fc-touch-link">
          {cluster.name}
        </Anchor>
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
  const f = findings(report, now);
  return (
    <Stack gap="md">
      <Card withBorder padding="md" component="section" data-testid="states">
        <Title order={2} fz={16} mb="xs">
          Clusters by state
        </Title>
        {f.states.length === 0 ? (
          <Text size="sm" c="dimmed">
            No clusters.
          </Text>
        ) : (
          <Group gap="lg">
            {f.states.map(([state, n]) => (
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
          testId="quotas"
          none="No person and no team is near a limit."
          rows={f.quotas}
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
              <ShareBadge share={s.quota.share} />
            </>
          )}
        />
        <Finding title="Blocked" testId="blocked" none="No cluster is blocked." rows={f.blocked} rowKey={(c) => c.name} render={(c) => <ClusterLine cluster={c} note={<PhaseBadge cluster={{ phase: c.state, deleting: false }} />} />} />
        <Finding title="Expiring in 24 hours" testId="expiring" none="No cluster ends soon." rows={f.expiring} rowKey={(c) => c.name} render={(c) => <ClusterLine cluster={c} note={formatRelative(c.expiresAt, now)} />} />
        <Finding title="No Pod for 7 days" testId="idle" none="Every cluster is in use." rows={f.idle} rowKey={(c) => c.name} render={(c) => <ClusterLine cluster={c} note={`last Pod ${formatRelative(c.idleSince, now)}`} />} />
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
