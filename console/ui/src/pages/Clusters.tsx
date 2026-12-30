import { EmptyState, useCan } from '@franshub/ui-shell';
import { Alert, Anchor, Button, Group, SegmentedControl, Select, SimpleGrid, Stack, Text, TextInput } from '@mantine/core';
import { IconPlus, IconStack2 } from '@tabler/icons-react';
import { useState } from 'react';
import { Link } from 'react-router';
import { useClusters } from '../api/hooks';
import type { Cluster, LimitedResource } from '../api/types';
import { PageHeader } from '../components/PageHeader';
import { PhaseBadge } from '../components/PhaseBadge';
import { QueryState, StaleAlert } from '../components/QueryState';
import { PagedRecords, type Column } from '../components/Records';
import { useAnywhere } from '../lib/access';
import { RESOURCES, shareText } from '../lib/budget';
import { formatDateTime, formatRelative, ownerText } from '../lib/format';
import { phaseOf } from '../lib/phase';
import { percent } from '../lib/quantity';

/** The highest share of the budget that Pods and volumes take; `null` when the cluster reports nothing. */
function usedShare(c: Cluster): { share: number; of: LimitedResource | null } | null {
  if (!c.used) return null;
  let highest: { share: number; of: LimitedResource | null } = { share: 0, of: null };
  for (const [key] of RESOURCES) {
    const share = percent(c.used[key], c.budget[key]);
    if (share !== null && share > highest.share) highest = { share, of: key };
  }
  return highest;
}

const ends = (c: Cluster) => (
  <span title={formatDateTime(c.expiresAt)}>
    {c.expiresAt ? formatRelative(c.expiresAt) : 'never'}
    {c.expiryReason === 'Idle' && ' if unused'}
  </span>
);

function NameLink({ cluster }: { cluster: Cluster }) {
  return (
    <Anchor component={Link} to={`/clusters/${encodeURIComponent(cluster.name)}`} fw={700} className="fc-touch-link">
      {cluster.name}
    </Anchor>
  );
}

/** Two lines per cluster on phones. The page of the cluster has the rest. */
function ClusterCard({ cluster, showOwner }: { cluster: Cluster; showOwner: boolean }) {
  const used = usedShare(cluster);
  const about = [showOwner && ownerText(cluster), cluster.team, used && `${shareText(used.share, used.of)} used`].filter(Boolean);
  return (
    <>
      <Group justify="space-between" wrap="nowrap" gap="xs">
        <div className="fc-break">
          <NameLink cluster={cluster} />
        </div>
        <PhaseBadge cluster={cluster} />
      </Group>
      <Text size="xs" c="dimmed" className="fc-break">
        {about.map((a) => `${String(a)} · `)}
        {cluster.expiresAt ? <>ends {ends(cluster)}</> : 'never ends'}
      </Text>
    </>
  );
}

const SORTS: Record<string, (a: Cluster, b: Cluster) => number> = {
  name: () => 0,
  share: (a, b) => (usedShare(b)?.share ?? -1) - (usedShare(a)?.share ?? -1),
  expires: (a, b) => (a.expiresAt ? Date.parse(a.expiresAt) : Infinity) - (b.expiresAt ? Date.parse(b.expiresAt) : Infinity) || 0,
};

const NO_TEAM = 'No team';

function columns(showOwner: boolean, showTeam: boolean): Column<Cluster>[] {
  return [
    {
      label: 'Name',
      plain: true,
      render: (c) => <NameLink cluster={c} />,
    },
    { label: 'State', render: (c) => <PhaseBadge cluster={c} /> },
    ...(showOwner ? [{ label: 'Owner', render: (c: Cluster) => ownerText(c) }] : []),
    ...(showTeam ? [{ label: 'Team', render: (c: Cluster) => c.team ?? '—' }] : []),
    { label: 'Profile', render: (c) => c.profile ?? '—' },
    { label: 'Budget', render: (c) => `${c.budget.cpu} CPU · ${c.budget.memory} · ${c.budget.storage}` },
    {
      label: 'Used of budget',
      render: (c) => {
        const used = usedShare(c);
        return used ? shareText(used.share, used.of) : '—';
      },
    },
    { label: 'Ends', render: ends },
  ];
}

export default function ClustersPage() {
  const clusters = useClusters();
  const admin = useCan('clusters:admin');
  const canCreate = useAnywhere('clusters:create');
  const [view, setView] = useState('all');
  const [text, setText] = useState('');
  const [team, setTeam] = useState<string | null>(null);
  const [owner, setOwner] = useState<string | null>(null);
  const [phase, setPhase] = useState<string | null>(null);
  const [sort, setSort] = useState('name');
  const create = canCreate && (
    <Button component={Link} to="/new" leftSection={<IconPlus size={16} />}>
      New cluster
    </Button>
  );
  return (
    <>
      <PageHeader title="Clusters" subtitle="Virtual Kubernetes clusters." actions={create} />
      <QueryState query={clusters}>
        {() => {
          const all = clusters.data?.items ?? [];
          const others = admin || all.some((c) => !c.own);
          const own = others && view === 'own';
          const base = own ? all.filter((c) => c.own) : all;
          const values = (of: (c: Cluster) => string) => [...new Set(all.map(of))].sort((a, b) => a.localeCompare(b));
          const teamOf = (c: Cluster) => c.team ?? NO_TEAM;
          const hasTeams = all.some((c) => c.team);
          const filters = [
            { label: 'Team', value: team, set: setTeam, of: teamOf, shown: hasTeams },
            { label: 'Owner', value: owner, set: setOwner, of: ownerText, shown: others },
            { label: 'State', value: phase, set: setPhase, of: phaseOf, shown: true },
          ].filter((f) => f.shown);
          const wanted = text.trim().toLowerCase();
          const rows = base.filter((c) => c.name.includes(wanted) && filters.every((f) => !f.value || f.of(c) === f.value)).sort(SORTS[sort]);
          const reset = () => (setText(''), setTeam(null), setOwner(null), setPhase(null));
          return (
            <Stack gap="sm">
              <StaleAlert since={clusters.data?.staleSince} />
              {others && (
                <SegmentedControl
                  aria-label="Show"
                  value={view}
                  onChange={setView}
                  data={[
                    { value: 'all', label: `All (${String(all.length)})` },
                    { value: 'own', label: `Mine (${String(all.filter((c) => c.own).length)})` },
                  ]}
                  w={{ base: '100%', sm: 260 }}
                />
              )}
              {clusters.data?.truncated && <Alert color="yellow">The list is too long. Only the first {all.length} clusters are shown.</Alert>}
              {all.length > 1 && (
                <SimpleGrid cols={{ base: 2, md: filters.length + 2 }} spacing="sm">
                  <TextInput label="Search by name" value={text} onChange={(e) => setText(e.currentTarget.value)} autoComplete="off" autoCapitalize="none" spellCheck={false} />
                  {filters.map((f) => (
                    <Select key={f.label} label={f.label} placeholder="Any" value={f.value} onChange={f.set} data={values(f.of)} clearable searchable={f.label !== 'State'} />
                  ))}
                  <Select label="Sort by" value={sort} onChange={(v) => setSort(v ?? 'name')} allowDeselect={false} data={[{ value: 'name', label: 'Name' }, { value: 'share', label: 'Used of budget' }, { value: 'expires', label: 'Ends first' }]} />
                </SimpleGrid>
              )}
              {rows.length === 0 && base.length > 0 ? (
                <EmptyState icon={<IconStack2 size={26} />} title="No cluster matches" action={<Button variant="default" onClick={reset}>Clear filters</Button>} />
              ) : rows.length === 0 ? (
                <EmptyState
                  icon={<IconStack2 size={26} />}
                  title={own ? 'You have no clusters' : 'No clusters'}
                  description={canCreate ? 'Create one from a profile.' : 'You cannot create clusters. Ask an administrator for the developer role.'}
                  action={create || undefined}
                />
              ) : (
                <>
                  <PagedRecords
                    key={[view, wanted, team, owner, phase, sort].join('|')}
                    label="Clusters"
                    testId="cluster-row"
                    columns={columns(others, hasTeams)}
                    rows={rows}
                    rowKey={(c) => c.name}
                    card={(c) => <ClusterCard cluster={c} showOwner={others} />}
                  />
                  <Text size="xs" c="dimmed">
                    This list refreshes by itself.
                  </Text>
                </>
              )}
            </Stack>
          );
        }}
      </QueryState>
    </>
  );
}
