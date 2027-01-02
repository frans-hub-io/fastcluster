import { EmptyState, useCan } from '@franshub/ui-shell';
import { Alert, Anchor, Badge, Card, Group, SegmentedControl, Select, SimpleGrid, Stack, Text, TextInput, Title } from '@mantine/core';
import { IconChartBar } from '@tabler/icons-react';
import { useState } from 'react';
import { Link, useSearchParams } from 'react-router';
import { useTeams, useUsage } from '../api/hooks';
import type { ClusterUsage, Member, Resources, SubjectUsage, Team, UsageReport } from '../api/types';
import { BlockedInTeam } from '../components/BlockedSignIn';
import { PageHeader } from '../components/PageHeader';
import { PhaseBadge } from '../components/PhaseBadge';
import { QueryState, StaleAlert } from '../components/QueryState';
import { QuotaCard, ShareBadge, UsedOf } from '../components/Quota';
import { PagedRecords, type Column } from '../components/Records';
import { shareText } from '../lib/budget';
import { atRisk, CLUSTER_LISTS, clustersIn, isClusterList } from '../lib/findings';
import { formatDateTime, formatRelative, ownerText } from '../lib/format';
import { usagePhase } from '../lib/phase';
import { percent } from '../lib/quantity';

const amounts = (r: Resources) => `${r.cpu} CPU · ${r.memory} · ${r.storage}`;
const byShare = (a: { share: number; name: string }, b: { share: number; name: string }) => b.share - a.share || a.name.localeCompare(b.name);

function clusterColumns(showOwner: boolean, showTeam: boolean): Column<ClusterUsage>[] {
  return [
    {
      label: 'Name',
      plain: true,
      render: (c) =>
        c.open ? (
          <Anchor component={Link} to={`/clusters/${encodeURIComponent(c.name)}`} fw={700} className="fc-touch-link">
            {c.name}
          </Anchor>
        ) : (
          <b>{c.name}</b>
        ),
    },
    { label: 'State', render: (c) => <PhaseBadge cluster={usagePhase(c)} /> },
    ...(showOwner ? [{ label: 'Owner', render: (c: ClusterUsage) => ownerText(c) }] : []),
    ...(showTeam ? [{ label: 'Team', render: (c: ClusterUsage) => c.team ?? '—' }] : []),
    { label: 'Ends', render: (c) => <span title={formatDateTime(c.expiresAt)}>{c.expiresAt ? formatRelative(c.expiresAt) : 'never'}</span> },
    { label: 'No Pod since', render: (c) => <span title={formatDateTime(c.idleSince)}>{c.idleSince ? formatRelative(c.idleSince) : '—'}</span> },
    { label: 'CPU used of granted', render: (c) => <UsedOf used={c.used.cpu} granted={c.granted.cpu} label="CPU" /> },
    { label: 'Memory used of granted', render: (c) => <UsedOf used={c.used.memory} granted={c.granted.memory} label="Memory" /> },
    { label: 'Storage used of granted', render: (c) => <UsedOf used={c.used.storage} granted={c.granted.storage} label="Storage" /> },
    { label: 'Highest', render: (c) => shareText(c.share, c.shareOf) },
  ];
}

const MEMBERS: Column<Member>[] = [
  { label: 'Member', plain: true, render: (m) => <b>{m.name}</b> },
  { label: 'Share of the team limit', render: (m) => <ShareBadge share={m.share} of={m.shareOf} /> },
  { label: 'Clusters', render: (m) => m.granted.clusters },
  { label: 'CPU used of granted', render: (m) => <UsedOf used={m.used.cpu} granted={m.granted.cpu} label="CPU" /> },
  { label: 'Memory used of granted', render: (m) => <UsedOf used={m.used.memory} granted={m.granted.memory} label="Memory" /> },
  { label: 'Storage used of granted', render: (m) => <UsedOf used={m.used.storage} granted={m.granted.storage} label="Storage" /> },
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
  { label: 'Share of the limit', render: (s) => <ShareBadge share={s.quota.share} of={s.quota.shareOf} /> },
  { label: 'Clusters of the limit', render: (s) => `${String(s.quota.granted.clusters)} of ${String(s.quota.limit.clusters)}` },
  { label: 'CPU granted of the limit', render: (s) => <UsedOf used={s.quota.granted.cpu} granted={s.quota.limit.cpu} label="CPU" /> },
  { label: 'Memory granted of the limit', render: (s) => <UsedOf used={s.quota.granted.memory} granted={s.quota.limit.memory} label="Memory" /> },
  { label: 'Storage granted of the limit', render: (s) => <UsedOf used={s.quota.granted.storage} granted={s.quota.limit.storage} label="Storage" /> },
  { label: 'Used by Pods and volumes', render: (s) => amounts(s.quota.used) },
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

const freeShare = (c: ClusterUsage, key: keyof Resources) => 100 - (percent(c.used[key], c.granted[key]) ?? 100);

/** `given` keeps the order of the list that opened the page. */
const CLUSTER_SORTS: Record<'given' | 'cpu' | 'memory' | 'storage' | 'free', { label: string; by?: (c: ClusterUsage) => number }> = {
  given: { label: 'As listed' },
  cpu: { label: 'Share of CPU used', by: (c) => percent(c.used.cpu, c.granted.cpu) ?? -1 },
  memory: { label: 'Share of memory used', by: (c) => percent(c.used.memory, c.granted.memory) ?? -1 },
  storage: { label: 'Share of storage used', by: (c) => percent(c.used.storage, c.granted.storage) ?? -1 },
  free: { label: 'Least used', by: (c) => freeShare(c, 'cpu') + freeShare(c, 'memory') },
};

const SUBJECT_SORTS: Record<string, { label: string; by: (s: SubjectUsage) => number }> = {
  share: { label: 'Highest share', by: (s) => s.quota.share },
  cpu: { label: 'Share of CPU granted', by: (s) => percent(s.quota.granted.cpu, s.quota.limit.cpu) ?? -1 },
  memory: { label: 'Share of memory granted', by: (s) => percent(s.quota.granted.memory, s.quota.limit.memory) ?? -1 },
  storage: { label: 'Share of storage granted', by: (s) => percent(s.quota.granted.storage, s.quota.limit.storage) ?? -1 },
  name: { label: 'Name', by: () => 0 },
};

function ClusterRows({ rows, showOwner = false, showTeam = false }: { rows: ClusterUsage[]; showOwner?: boolean; showTeam?: boolean }) {
  const [sort, setSort] = useState<keyof typeof CLUSTER_SORTS>('given');
  if (rows.length === 0) return <Text c="dimmed">No clusters.</Text>;
  const { by } = CLUSTER_SORTS[sort];
  return (
    <Stack gap="sm">
      {rows.length > 1 && <Select label="Compare by" value={sort} onChange={(v) => setSort((v ?? 'given') as keyof typeof CLUSTER_SORTS)} allowDeselect={false} data={Object.entries(CLUSTER_SORTS).map(([value, { label }]) => ({ value, label }))} maw={{ sm: 320 }} />}
      <PagedRecords key={sort} label="Clusters" testId="usage-cluster" columns={clusterColumns(showOwner, showTeam)} rows={by ? [...rows].sort((a, b) => by(b) - by(a) || a.name.localeCompare(b.name)) : rows} rowKey={(c) => c.name} />
    </Stack>
  );
}

function Person({ report, mine }: { report: UsageReport; mine: boolean }) {
  if (!report.quota) return null;
  const name = report.scope.replace(/^owner:/, '');
  return (
    <Stack gap="lg">
      <QuotaCard title={mine ? 'Your quota' : `Quota of ${name}`} quota={report.quota} />
      <Section title="Clusters">
        <ClusterRows rows={[...report.clusters].sort(byShare)} showTeam />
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
      {team?.lead && <BlockedInTeam team={name} />}
      <QuotaCard title={`Quota of the team ${name}`} quota={report.quota} />
      {report.members ? (
        <>
          <Section title="Members with clusters">
            {report.members.length === 0 ? <Text c="dimmed">Nobody has a cluster in this team.</Text> : <PagedRecords label="Members" testId="usage-member" columns={MEMBERS} rows={[...report.members].sort(byShare)} rowKey={(m) => m.name} />}
          </Section>
          <Section title="Clusters">
            <ClusterRows rows={[...report.clusters].sort(byShare)} showOwner />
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

function Everything({ report, risk }: { report: UsageReport; risk: boolean }) {
  const [text, setText] = useState('');
  const [kind, setKind] = useState('all');
  const [sort, setSort] = useState('share');
  const by = SUBJECT_SORTS[sort]?.by;
  const rows = (report.subjects ?? [])
    .filter((s) => (!risk || atRisk(s)) && (kind === 'all' || s.kind === kind) && s.name.toLowerCase().includes(text.trim().toLowerCase()))
    .sort((a, b) => (by ? by(b) - by(a) : 0) || a.name.localeCompare(b.name));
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
                  {allocatable} allocatable
                </Text>
              )}
            </div>
          ))}
        </SimpleGrid>
        {host && (
          <Text size="xs" c="dimmed" mt="sm" data-testid="host">
            Allocatable is what the {host.nodes} schedulable {host.nodes === 1 ? 'node offers' : 'nodes offer'} to all Pods of the host. Other workloads share it, so it is not free space.
          </Text>
        )}
      </Card>
      <Section title={risk ? 'People and teams from 80 % of a limit' : 'People and teams'}>
        <SimpleGrid cols={{ base: 1, sm: 3 }} spacing="sm">
          <TextInput label="Filter by name" value={text} onChange={(e) => setText(e.currentTarget.value)} autoComplete="off" />
          <Select label="Kind" value={kind} onChange={(v) => setKind(v ?? 'all')} allowDeselect={false} data={[{ value: 'all', label: 'People and teams' }, { value: 'owner', label: 'People' }, { value: 'team', label: 'Teams' }]} />
          <Select label="Sort by" value={sort} onChange={(v) => setSort(v ?? 'share')} allowDeselect={false} data={Object.entries(SUBJECT_SORTS).map(([value, { label }]) => ({ value, label }))} />
        </SimpleGrid>
        {rows.length === 0 ? <Text c="dimmed">Nothing matches.</Text> : <PagedRecords key={`${text}|${kind}|${sort}|${String(risk)}`} label="People and teams" testId="usage-subject" columns={SUBJECTS} rows={rows} rowKey={(s) => `${s.kind}:${s.name}`} />}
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
  const list = scope === 'all' ? params.get('show') : null;
  const tab = scope.startsWith('team:') || scope === 'team' ? 'team' : scope === 'all' || scope.startsWith('owner:') ? 'all' : 'me';
  const wanted = scope === 'team' ? (items[0] ? `team:${items[0].name}` : null) : scope;
  const usage = useUsage(wanted ?? '', wanted !== null);
  const show = (next: string) => setParams(next === 'me' ? {} : { scope: next });
  const team = wanted?.startsWith('team:') ? items.find((t) => `team:${t.name}` === wanted) : undefined;
  return (
    <>
      <PageHeader title="Usage" subtitle="Granted is the sum of cluster budgets and counts against the limit. Used is the sum of the limits of running Pods and of requested storage. It is not a measurement." />
      <Stack gap="md">
        <StaleAlert since={usage.data?.staleSince} />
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
        {(scope.startsWith('owner:') || list) && (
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
              if (isClusterList(list)) {
                return (
                  <Section title={CLUSTER_LISTS[list].title}>
                    <ClusterRows rows={clustersIn(list, report, usage.dataUpdatedAt)} showOwner showTeam />
                  </Section>
                );
              }
              return scope === 'all' ? <Everything report={report} risk={list === 'quotas'} /> : <Person report={report} mine={scope === 'me'} />;
            }}
          </QueryState>
        )}
      </Stack>
    </>
  );
}
