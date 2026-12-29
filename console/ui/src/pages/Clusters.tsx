import { EmptyState, useCan } from '@franshub/ui-shell';
import { Alert, Anchor, Button, SegmentedControl, Stack, Text } from '@mantine/core';
import { IconPlus, IconStack2 } from '@tabler/icons-react';
import { useState } from 'react';
import { Link } from 'react-router';
import { useClusters } from '../api/hooks';
import type { Cluster } from '../api/types';
import { PageHeader } from '../components/PageHeader';
import { PhaseBadge } from '../components/PhaseBadge';
import { QueryState } from '../components/QueryState';
import { Records, type Column } from '../components/Records';
import { formatDateTime, formatRelative } from '../lib/format';

function columns(showOwner: boolean): Column<Cluster>[] {
  return [
    {
      label: 'Name',
      plain: true,
      render: (c) => (
        <Anchor component={Link} to={`/clusters/${encodeURIComponent(c.name)}`} fw={700} className="fc-touch-link">
          {c.name}
        </Anchor>
      ),
    },
    { label: 'State', render: (c) => <PhaseBadge cluster={c} /> },
    ...(showOwner ? [{ label: 'Owner', render: (c: Cluster) => c.owner }] : []),
    { label: 'Profile', render: (c) => c.profile ?? '—' },
    { label: 'Budget', render: (c) => `${c.budget.cpu} CPU · ${c.budget.memory} · ${c.budget.storage}` },
    { label: 'Expires', render: (c) => <span title={formatDateTime(c.expiresAt)}>{c.expiresAt ? formatRelative(c.expiresAt) : 'never'}</span> },
  ];
}

export default function ClustersPage() {
  const clusters = useClusters();
  const admin = useCan('clusters:admin');
  const canCreate = useCan('clusters:create');
  const [view, setView] = useState('all');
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
          const own = admin && view === 'own';
          const rows = own ? all.filter((c) => c.own) : all;
          return (
            <Stack gap="sm">
              {admin && (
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
              {rows.length === 0 ? (
                <EmptyState
                  icon={<IconStack2 size={26} />}
                  title={own ? 'You have no clusters' : 'No clusters'}
                  description={canCreate ? 'Create one from a profile.' : 'You cannot create clusters. Ask an administrator for the developer role.'}
                  action={create || undefined}
                />
              ) : (
                <>
                  <Records label="Clusters" testId="cluster-row" columns={columns(admin)} rows={rows} rowKey={(c) => c.name} />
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
