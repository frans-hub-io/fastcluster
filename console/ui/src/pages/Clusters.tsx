import { EmptyState, useCan } from '@franshub/ui-shell';
import { Alert, Anchor, Button, Group, SegmentedControl, Select, SimpleGrid, Stack, Text, TextInput } from '@mantine/core';
import { IconPlus, IconStack2 } from '@tabler/icons-react';
import { Link, useSearchParams } from 'react-router';
import { useClusters } from '../api/hooks';
import type { Cluster } from '../api/types';
import { AttentionList } from '../components/Attention';
import { ClusterMenu } from '../components/ClusterMenu';
import { PageHeader } from '../components/PageHeader';
import { PhaseBadge } from '../components/PhaseBadge';
import { QueryState, StaleAlert } from '../components/QueryState';
import { QuotaLeft } from '../components/QuotaLeft';
import { PagedRecords, type Column } from '../components/Records';
import { AskAdministrator } from '../components/Support';
import { useAnywhere } from '../lib/access';
import { attention, usedShare } from '../lib/attention';
import { shareText } from '../lib/budget';
import { formatDateTime, formatRelative, ownerText } from '../lib/format';
import { NO_PROFILE, NO_TEAM } from '../lib/names';
import { phaseOf } from '../lib/phase';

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
        <Group gap={4} wrap="nowrap">
          <PhaseBadge cluster={cluster} />
          <ClusterMenu cluster={cluster} />
        </Group>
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

const profileOf = (c: Cluster) => c.profile ?? NO_PROFILE;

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
    { label: 'Actions', plain: true, render: (c) => <ClusterMenu cluster={c} /> },
  ];
}

const ANY = ['q', 'team', 'owner', 'state', 'profile'] as const;

export default function ClustersPage() {
  const clusters = useClusters();
  const admin = useCan('clusters:admin');
  const canCreate = useAnywhere('clusters:create');
  // The address keeps the filters, so a link or the way back shows the same list.
  const [params, setParams] = useSearchParams();
  const set = (key: string, value: string | null) =>
    setParams(
      (old) => {
        const next = new URLSearchParams(old);
        if (value) next.set(key, value);
        else next.delete(key);
        return next;
      },
      { replace: true },
    );
  const view = params.get('view') === 'own' ? 'own' : 'all';
  const text = params.get('q') ?? '';
  const sort = Object.hasOwn(SORTS, params.get('sort') ?? '') ? (params.get('sort') as string) : 'name';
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
            { key: 'team', label: 'Team', of: teamOf, shown: hasTeams },
            { key: 'owner', label: 'Owner', of: ownerText, shown: others },
            { key: 'profile', label: 'Profile', of: profileOf, shown: values(profileOf).length > 1 },
            { key: 'state', label: 'State', of: phaseOf, shown: true },
          ]
            .filter((f) => f.shown)
            .map((f) => ({ ...f, value: params.get(f.key) }));
          const wanted = text.trim().toLowerCase();
          const rows = base.filter((c) => c.name.includes(wanted) && filters.every((f) => !f.value || f.of(c) === f.value)).sort(SORTS[sort]);
          const filtered = wanted !== '' || filters.some((f) => f.value);
          const reset = () =>
            setParams(
              (old) => {
                const next = new URLSearchParams(old);
                for (const key of ANY) next.delete(key);
                return next;
              },
              { replace: true },
            );
          return (
            <Stack gap="md">
              <StaleAlert since={clusters.data?.staleSince} />
              {others && (
                <SegmentedControl
                  aria-label="Show"
                  value={view}
                  onChange={(v) => set('view', v === 'own' ? v : null)}
                  data={[
                    { value: 'all', label: `All (${String(all.length)})` },
                    { value: 'own', label: `Mine (${String(all.filter((c) => c.own).length)})` },
                  ]}
                  w={{ base: '100%', sm: 260 }}
                />
              )}
              {!filtered && <AttentionList items={attention(base)} administrator={admin} showOwner={others} />}
              {canCreate && !filtered && <QuotaLeft />}
              {clusters.data?.truncated && <Alert color="yellow">The list is too long. Only the first {all.length} clusters are shown.</Alert>}
              {all.length > 1 && (
                <SimpleGrid cols={{ base: 2, md: Math.min(6, filters.length + 2) }} spacing="sm">
                  <TextInput label="Search by name" value={text} onChange={(e) => set('q', e.currentTarget.value)} autoComplete="off" autoCapitalize="none" spellCheck={false} />
                  {filters.map((f) => (
                    <Select key={f.label} label={f.label} placeholder="Any" value={f.value} onChange={(v) => set(f.key, v)} data={[...new Set([...values(f.of), ...(f.value ? [f.value] : [])])]} clearable searchable={f.label !== 'State'} />
                  ))}
                  <Select label="Sort by" value={sort} onChange={(v) => set('sort', v === 'name' ? null : v)} allowDeselect={false} data={[{ value: 'name', label: 'Name' }, { value: 'share', label: 'Used of budget' }, { value: 'expires', label: 'Ends first' }]} />
                </SimpleGrid>
              )}
              {rows.length === 0 && base.length > 0 ? (
                <EmptyState icon={<IconStack2 size={26} />} title="No cluster matches" action={<Button variant="default" onClick={reset}>Clear filters</Button>} />
              ) : rows.length === 0 ? (
                <>
                  <EmptyState icon={<IconStack2 size={26} />} title={own ? 'You have no clusters' : 'No clusters'} description={canCreate ? 'Create one from a profile.' : undefined} action={create || undefined} />
                  {!canCreate && <AskAdministrator>You cannot create clusters. Ask your administrator for the developer role.</AskAdministrator>}
                </>
              ) : (
                <>
                  <PagedRecords
                    key={params.toString()}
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
