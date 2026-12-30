import { EmptyState, useCan, useMe } from '@franshub/ui-shell';
import { Alert, Anchor, Badge, Card, Group, SegmentedControl, Select, SimpleGrid, Stack, Text, TextInput, Title } from '@mantine/core';
import { IconChartBar } from '@tabler/icons-react';
import { useState } from 'react';
import { Link, useSearchParams } from 'react-router';
import { useTeams, useUsage } from '../api/hooks';
import type { ClusterUsage, Member, Resources, SubjectUsage, Team, UsageReport } from '../api/types';
import { PageHeader } from '../components/PageHeader';
import { PhaseBadge } from '../components/PhaseBadge';
import { QueryState } from '../components/QueryState';
import { QuotaCard, ShareBadge } from '../components/Quota';
import { Records, type Column } from '../components/Records';
import { shareText } from '../lib/budget';
import { ownerText } from '../lib/format';

const amounts = (r: Resources) => `${r.cpu} CPU · ${r.memory} · ${r.storage}`;
const byShare = (a: { share: number; name: string }, b: { share: number; name: string }) => b.share - a.share || a.name.localeCompare(b.name);

function clusterColumns(showOwner: boolean, canOpen: (c: ClusterUsage) => boolean): Column<ClusterUsage>[] {
  return [
    {
      label: 'Name',
      plain: true,
      render: (c) =>
        canOpen(c) ? (
          <Anchor component={Link} to={`/clusters/${encodeURIComponent(c.name)}`} fw={700} className="fc-touch-link">
            {c.name}
          </Anchor>
        ) : (
          <b>{c.name}</b>
        ),
    },
    { label: 'State', render: (c) => <PhaseBadge cluster={{ phase: c.state, deleting: c.state === 'Deleting' }} /> },
    showOwner ? { label: 'Owner', render: (c) => ownerText(c) } : { label: 'Team', render: (c) => c.team ?? '—' },
    { label: 'Granted', render: (c) => amounts(c.granted) },
    { label: 'Used', render: (c) => amounts(c.used) },
    { label: 'Used of granted', render: (c) => shareText(c.share) },
  ];
}

const MEMBERS: Column<Member>[] = [
  { label: 'Member', plain: true, render: (m) => <b>{m.name}</b> },
  { label: 'Share of the team limit', render: (m) => <ShareBadge share={m.share} /> },
  { label: 'Clusters', render: (m) => m.granted.clusters },
  { label: 'Granted', render: (m) => amounts(m.granted) },
  { label: 'Used', render: (m) => amounts(m.used) },
];

const SUBJECTS: Column<SubjectUsage>[] = [
  {
    label: 'Name',
    plain: true,
    render: (s) => (
      <Group gap="xs">
        <Anchor component={Link} to={`/usage?scope=${encodeURIComponent(`${s.kind}:${s.name}`)}`} fw={700} className="fc-touch-link">
          {s.name}
        </Anchor>
        {!s.known && <UnknownTeam />}
      </Group>
    ),
  },
  { label: 'Kind', render: (s) => (s.kind === 'team' ? 'Team' : 'Person') },
  { label: 'Share of the limit', render: (s) => <ShareBadge share={s.quota.share} /> },
  { label: 'Clusters', render: (s) => `${String(s.quota.granted.clusters)} of ${String(s.quota.limit.clusters)}` },
  { label: 'Granted', render: (s) => amounts(s.quota.granted) },
  { label: 'Used', render: (s) => amounts(s.quota.used) },
];

function UnknownTeam() {
  return (
    <Badge variant="light" color="yellow">
      no access rule
    </Badge>
  );
}

function Section({ title, children }: { title: string; children: React.ReactNode }) {
  return (
    <Stack gap="xs" component="section">
      <Title order={2} fz={18}>
        {title}
      </Title>
      {children}
    </Stack>
  );
}

function ClusterRows({ report, showOwner, lead }: { report: UsageReport; showOwner: boolean; lead: boolean }) {
  const admin = useCan('clusters:admin');
  const name = useMe().me?.name;
  if (report.clusters.length === 0) return <Text c="dimmed">No clusters.</Text>;
  return <Records label="Clusters" testId="usage-cluster" columns={clusterColumns(showOwner, (c) => admin || lead || (c.ownerKind === 'User' && c.owner === name))} rows={[...report.clusters].sort(byShare)} rowKey={(c) => c.name} />;
}

function Person({ report, mine }: { report: UsageReport; mine: boolean }) {
  if (!report.quota) return null;
  const name = report.scope.replace(/^owner:/, '');
  return (
    <Stack gap="lg">
      <QuotaCard title={mine ? 'Your quota' : `Quota of ${name}`} quota={report.quota} />
      <Section title="Clusters">
        <ClusterRows report={report} showOwner={false} lead={false} />
      </Section>
    </Stack>
  );
}

function TeamUsage({ report, team }: { report: UsageReport; team: Team | undefined }) {
  if (!report.quota) return null;
  const name = report.scope.replace(/^team:/, '');
  return (
    <Stack gap="lg">
      {team && !team.known && (
        <Alert color="yellow" title="No access rule names this team">
          It is written on a cluster, but gives nobody rights.
        </Alert>
      )}
      <QuotaCard title={`Quota of the team ${name}`} quota={report.quota} />
      {report.members ? (
        <>
          <Section title="Members with clusters">
            {report.members.length === 0 ? <Text c="dimmed">Nobody has a cluster in this team.</Text> : <Records label="Members" testId="usage-member" columns={MEMBERS} rows={[...report.members].sort(byShare)} rowKey={(m) => m.name} />}
          </Section>
          <Section title="Clusters">
            <ClusterRows report={report} showOwner lead={team?.lead ?? false} />
          </Section>
        </>
      ) : (
        <Text size="sm" c="dimmed">
          Members and their clusters are visible to the leads of the team.
        </Text>
      )}
    </Stack>
  );
}

function Everything({ report }: { report: UsageReport }) {
  const [text, setText] = useState('');
  const [kind, setKind] = useState('all');
  const [sort, setSort] = useState('share');
  const rows = (report.subjects ?? [])
    .filter((s) => (kind === 'all' || s.kind === kind) && s.name.toLowerCase().includes(text.trim().toLowerCase()))
    .sort((a, b) => (sort === 'share' ? b.quota.share - a.quota.share : 0) || a.name.localeCompare(b.name));
  const host = report.host;
  const totals = [
    ['Clusters', String(report.granted.clusters), null, null],
    ['CPU', report.granted.cpu, report.used.cpu, host?.cpu],
    ['Memory', report.granted.memory, report.used.memory, host?.memory],
    ['Storage', report.granted.storage, report.used.storage, null],
  ] as const;
  return (
    <Stack gap="lg">
      <Card withBorder padding="md" data-testid="installation">
        <Text fw={700} component="h2" mb="sm">
          Installation
        </Text>
        <SimpleGrid cols={{ base: 2, md: 4 }} spacing="md">
          {totals.map(([label, granted, used, allocatable]) => (
            <div key={label} className="fc-break">
              <Text size="xs" c="dimmed">
                {label}
              </Text>
              <Text fw={700} size="xl">
                {granted}
              </Text>
              <Text size="xs" c="dimmed">
                {used === null ? 'in total' : `granted, ${used} used`}
              </Text>
              {allocatable && (
                <Text size="xs" c="dimmed">
                  {allocatable} on {host?.nodes} {host?.nodes === 1 ? 'node' : 'nodes'}
                </Text>
              )}
            </div>
          ))}
        </SimpleGrid>
      </Card>
      <Section title="People and teams">
        <SimpleGrid cols={{ base: 1, sm: 3 }} spacing="sm">
          <TextInput label="Filter by name" value={text} onChange={(e) => setText(e.currentTarget.value)} autoComplete="off" />
          <Select label="Kind" value={kind} onChange={(v) => setKind(v ?? 'all')} allowDeselect={false} data={[{ value: 'all', label: 'People and teams' }, { value: 'owner', label: 'People' }, { value: 'team', label: 'Teams' }]} />
          <Select label="Sort by" value={sort} onChange={(v) => setSort(v ?? 'share')} allowDeselect={false} data={[{ value: 'share', label: 'Highest share' }, { value: 'name', label: 'Name' }]} />
        </SimpleGrid>
        {rows.length === 0 ? <Text c="dimmed">Nothing matches.</Text> : <Records label="People and teams" testId="usage-subject" columns={SUBJECTS} rows={rows} rowKey={(s) => `${s.kind}:${s.name}`} />}
      </Section>
    </Stack>
  );
}

export default function UsagePage() {
  const [params, setParams] = useSearchParams();
  const everything = useCan('usage:read');
  const teams = useTeams();
  const items = teams.data?.items ?? [];
  const scope = params.get('scope') ?? 'me';
  const tab = scope.startsWith('team:') || scope === 'team' ? 'team' : scope === 'all' || scope.startsWith('owner:') ? 'all' : 'me';
  const wanted = scope === 'team' ? (items[0] ? `team:${items[0].name}` : null) : scope;
  const usage = useUsage(wanted ?? '', wanted !== null);
  const show = (next: string) => setParams(next === 'me' ? {} : { scope: next });
  const team = wanted?.startsWith('team:') ? items.find((t) => `team:${t.name}` === wanted) : undefined;
  return (
    <>
      <PageHeader title="Usage" subtitle="Granted is the sum of cluster budgets and counts against the limit. Used is what running Pods and volumes take of it." />
      <Stack gap="md">
        {(items.length > 0 || everything) && (
          <SegmentedControl
            aria-label="Show"
            value={tab}
            onChange={show}
            data={[{ value: 'me', label: 'Mine' }, ...(items.length > 0 ? [{ value: 'team', label: 'Team' }] : []), ...(everything ? [{ value: 'all', label: 'All' }] : [])]}
            w={{ base: '100%', sm: 320 }}
          />
        )}
        {tab === 'team' && items.length > 0 && <Select label="Team" value={team?.name ?? null} onChange={(v) => v && show(`team:${v}`)} data={items.map((t) => t.name)} allowDeselect={false} searchable={items.length > 8} maw={{ sm: 320 }} />}
        {scope.startsWith('owner:') && (
          <Anchor component={Link} to="/usage?scope=all" size="sm" className="fc-touch-link">
            ← All people and teams
          </Anchor>
        )}
        {wanted === null ? (
          <QueryState query={teams}>{() => <EmptyState icon={<IconChartBar size={26} />} title="No team" description="No access rule puts you in a team." />}</QueryState>
        ) : (
          <QueryState query={usage}>
            {() => {
              const report = usage.data;
              if (!report) return null;
              if (tab === 'team') return <TeamUsage report={report} team={team} />;
              return scope === 'all' ? <Everything report={report} /> : <Person report={report} mine={scope === 'me'} />;
            }}
          </QueryState>
        )}
      </Stack>
    </>
  );
}
