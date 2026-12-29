import { EmptyState } from '@franshub/ui-shell';
import { Alert, Button, Card, Group, Progress, SimpleGrid, Stack, Text, TextInput, Title } from '@mantine/core';
import { notifications } from '@mantine/notifications';
import { IconClockPlus, IconDownload, IconKey, IconTrash } from '@tabler/icons-react';
import { useCallback, useState, type SyntheticEvent, type ReactNode } from 'react';
import { Link, useParams } from 'react-router';
import { ApiError, errorMessage, request, API } from '../api/client';
import { useCluster, useDeleteCluster, useEvents, useExtendCluster, useInfo } from '../api/hooks';
import type { Cluster, Condition, EventList, Kubeconfig, KubeconfigKind } from '../api/types';
import { CopyButton } from '../components/Copy';
import { Dialog } from '../components/Dialog';
import { PageHeader } from '../components/PageHeader';
import { PhaseBadge } from '../components/PhaseBadge';
import { Loading, QueryState } from '../components/QueryState';
import { Records, type Column } from '../components/Records';
import { useCloseOnLeave } from '../components/useCloseOnLeave';
import { saveFile } from '../lib/download';
import { formatDateTime, formatRelative } from '../lib/format';
import { percent } from '../lib/quantity';
import { inTransition, pollInterval } from '../lib/phase';
import { expiryFor, extensionError } from '../lib/ttl';

function Section({ title, children, testId }: { title: string; children: ReactNode; testId?: string }) {
  return (
    <Stack gap="xs" component="section" data-testid={testId}>
      <Title order={2} fz={18}>
        {title}
      </Title>
      {children}
    </Stack>
  );
}

function Usage({ cluster }: { cluster: Cluster }) {
  const b = cluster.budget;
  const u = cluster.used;
  const rows = [
    ['CPU', u?.cpu, b.cpu],
    ['Memory', u?.memory, b.memory],
    ['Storage', u?.storage, b.storage],
    ['Ephemeral storage', u?.ephemeralStorage, b.ephemeralStorage],
    ['Pods', u?.pods, String(b.pods)],
  ] as const;
  return (
    <Card withBorder padding="md">
      <SimpleGrid cols={{ base: 1, sm: 2 }} spacing="md">
        {rows.map(([label, used, total]) => {
          const share = percent(used, total);
          return (
            <div key={label} className="fc-break">
              <Group justify="space-between" gap="xs">
                <Text size="sm">{label}</Text>
                <Text size="sm" c="dimmed">
                  {used ?? 'not reported'} of {total || '—'}
                </Text>
              </Group>
              <Progress value={share ?? 0} aria-label={`${label} used, percent`} mt={4} color={share !== null && share >= 90 ? 'orange' : undefined} />
            </div>
          );
        })}
      </SimpleGrid>
    </Card>
  );
}

const CONDITIONS: Column<Condition>[] = [
  { label: 'Condition', render: (c) => <b>{c.type}</b> },
  { label: 'Status', render: (c) => c.status },
  { label: 'Reason', render: (c) => c.reason || '—' },
  { label: 'Message', render: (c) => c.message || '—' },
  { label: 'Since', render: (c) => formatDateTime(c.lastTransitionTime) },
];

type ClusterEvent = EventList['items'][number];

const EVENTS: Column<ClusterEvent>[] = [
  { label: 'Type', render: (e) => e.type },
  { label: 'Reason', render: (e) => <b>{e.reason}</b> },
  { label: 'Message', render: (e) => e.message },
  { label: 'Count', render: (e) => e.count },
  { label: 'Last seen', render: (e) => formatDateTime(e.lastSeen) },
];

function Events({ name, interval }: { name: string; interval: number }) {
  const events = useEvents(name, interval);
  return (
    <QueryState query={events}>
      {() =>
        events.data?.items.length ? (
          <Records label="Events" testId="event-row" columns={EVENTS} rows={events.data.items} rowKey={(e, i) => `${e.reason}-${String(i)}`} />
        ) : (
          <Text size="sm" c="dimmed">
            No events yet.
          </Text>
        )
      }
    </QueryState>
  );
}

function ExtendDialog({ cluster, onClose }: { cluster: Cluster; onClose: () => void }) {
  const extend = useExtendCluster(cluster.name);
  const [ttl, setTtl] = useState(cluster.maxTtl ?? '');
  const problem = extensionError(cluster, ttl);
  const next = expiryFor(cluster.createdAt, ttl);
  const submit = (e: SyntheticEvent) => {
    e.preventDefault();
    if (problem) return;
    extend.mutate(ttl, {
      onSuccess: () => {
        notifications.show({ color: 'green', message: 'Expiry extended' });
        onClose();
      },
    });
  };
  return (
    <Dialog title="Extend the cluster" onClose={onClose}>
      <form onSubmit={submit} noValidate>
        <Stack gap="sm">
          <Text size="sm">
            Current time to live: <b>{cluster.ttl ?? 'none'}</b>. Expires {formatDateTime(cluster.expiresAt)}.
          </Text>
          <TextInput
            label="New time to live"
            description={`Counted from creation, not from now.${cluster.maxTtl ? ` At most ${cluster.maxTtl}.` : ''}`}
            value={ttl}
            onChange={(e) => (setTtl(e.currentTarget.value.trim()), extend.reset())}
            error={ttl && problem}
            autoComplete="off"
            autoCapitalize="none"
            data-autofocus
          />
          {!problem && next && <Text size="sm">New expiry: {formatDateTime(next)}</Text>}
          {extend.isError && (
            <Alert color="red" title="Not extended" role="alert">
              {errorMessage(extend.error)}
            </Alert>
          )}
          <Group justify="flex-end" gap="xs">
            <Button variant="default" onClick={onClose}>
              Cancel
            </Button>
            <Button type="submit" disabled={!!problem} loading={extend.isPending}>
              Extend
            </Button>
          </Group>
        </Stack>
      </form>
    </Dialog>
  );
}

function DeleteDialog({ cluster, onClose, onDeleted }: { cluster: Cluster; onClose: () => void; onDeleted: () => void }) {
  const remove = useDeleteCluster(cluster.name);
  const [typed, setTyped] = useState('');
  const submit = (e: SyntheticEvent) => {
    e.preventDefault();
    if (typed !== cluster.name) return;
    remove.mutate(undefined, {
      onSuccess: () => {
        onDeleted();
        onClose();
      },
    });
  };
  return (
    <Dialog title="Delete the cluster" onClose={onClose}>
      <form onSubmit={submit} noValidate>
        <Stack gap="sm">
          <Text size="sm" className="fc-break">
            This deletes <b>{cluster.name}</b> and everything in it. It cannot be undone.
          </Text>
          {cluster.volumes === 'Delete' ? (
            <Alert color="red" title="The data is deleted too">
              Its volumes and its database are deleted for good. Copy what you need first.
            </Alert>
          ) : (
            <Alert color="yellow" title="The volumes are kept">
              Its volumes and its database stay on the host. The name stays taken until an administrator releases them.
            </Alert>
          )}
          <TextInput label="Type the cluster name to confirm" value={typed} onChange={(e) => setTyped(e.currentTarget.value)} autoComplete="off" autoCapitalize="none" spellCheck={false} data-autofocus />
          {remove.isError && (
            <Alert color="red" title="Not deleted" role="alert">
              {errorMessage(remove.error)}
            </Alert>
          )}
          <Group justify="flex-end" gap="xs">
            <Button variant="default" onClick={onClose}>
              Cancel
            </Button>
            <Button type="submit" color="red" disabled={typed !== cluster.name} loading={remove.isPending}>
              Delete cluster
            </Button>
          </Group>
        </Stack>
      </form>
    </Dialog>
  );
}

/** The kubeconfig is a secret: it is held only here, never in the query or mutation cache, and goes with the dialog. */
function KubeconfigDialog({ cluster, signin, temporary, onClose }: { cluster: Cluster; signin: boolean; temporary: boolean; onClose: () => void }) {
  const [result, setResult] = useState<Kubeconfig | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState<KubeconfigKind | null>(null);
  useCloseOnLeave(onClose);

  const get = async (kind: KubeconfigKind) => {
    setBusy(kind);
    setError(null);
    try {
      setResult(await request<Kubeconfig>(`${API}/clusters/${encodeURIComponent(cluster.name)}/kubeconfig`, { method: 'POST', json: { kind } }));
    } catch (e) {
      setError(errorMessage(e));
    }
    setBusy(null);
  };

  return (
    <Dialog title="Kubeconfig" onClose={onClose}>
      <Stack gap="sm">
        {!result && (
          <>
            {temporary && (
              <Alert color="yellow" title="A temporary kubeconfig is a secret">
                Anyone who has the file can act as you in this cluster until it expires, at most 24 hours from its creation. Do not share it or commit it. The download is recorded in the audit log.
              </Alert>
            )}
            {signin && <Text size="sm">The sign-in kubeconfig holds no secret. kubectl signs you in through the browser.</Text>}
            <Group gap="xs">
              {signin && (
                <Button onClick={() => void get('signin')} loading={busy === 'signin'} disabled={!!busy}>
                  Get sign-in kubeconfig
                </Button>
              )}
              {temporary && (
                <Button variant={signin ? 'default' : 'filled'} onClick={() => void get('temporary')} loading={busy === 'temporary'} disabled={!!busy}>
                  Get temporary kubeconfig
                </Button>
              )}
              <Button variant="default" onClick={onClose}>
                Cancel
              </Button>
            </Group>
          </>
        )}
        {error && (
          <Alert color="red" title="No kubeconfig" role="alert">
            {error}
          </Alert>
        )}
        {result && (
          <Stack gap="sm" data-testid="kubeconfig-ready">
            {result.kind === 'temporary' ? (
              <Alert color="yellow" title="This file is a secret">
                It expires {formatDateTime(result.expiresAt)} ({formatRelative(result.expiresAt)}). Closing this dialog removes it from the page.
              </Alert>
            ) : (
              <Text size="sm">This file holds no secret.</Text>
            )}
            <Group gap="xs">
              <Button leftSection={<IconDownload size={16} />} onClick={() => saveFile(`${cluster.name}.kubeconfig.yaml`, result.kubeconfig)}>
                Download file
              </Button>
              <CopyButton value={result.kubeconfig} label="Copy kubeconfig" />
              <Button variant="default" onClick={onClose}>
                Done
              </Button>
            </Group>
          </Stack>
        )}
      </Stack>
    </Dialog>
  );
}

function Detail({ cluster, deleteRequested, onDeleteRequested }: { cluster: Cluster; deleteRequested: boolean; onDeleteRequested: () => void }) {
  const info = useInfo();
  const [dialog, setDialog] = useState<'extend' | 'delete' | 'kubeconfig' | null>(null);
  const close = useCallback(() => setDialog(null), []);
  const features = info.data?.features.kubeconfig;
  const { actions } = cluster;
  const facts: [string, ReactNode][] = [
    ['Owner', cluster.owner],
    ['Profile', cluster.profile ?? '—'],
    ['Kubernetes', cluster.kubernetesVersion ?? '—'],
    ['Pod security', cluster.podSecurity ?? '—'],
    ['Created', formatDateTime(cluster.createdAt)],
    ['Time to live', cluster.ttl ?? 'none'],
    ['Volumes on deletion', cluster.volumes === 'Delete' ? 'deleted' : 'kept'],
    ['Expires', cluster.expiresAt ? `${formatDateTime(cluster.expiresAt)} (${formatRelative(cluster.expiresAt)})` : 'never'],
    ['API endpoint', cluster.endpoint ?? '—'],
  ];
  const expiring = cluster.conditions.find((c) => c.type === 'Expiring' && c.status === 'True');
  return (
    <>
      <PageHeader
        back={{ label: 'Clusters', to: '/' }}
        title={cluster.name}
        badges={<PhaseBadge cluster={cluster} />}
        actions={
          (actions.kubeconfig || actions.extend || actions.delete) && (
            <>
              {actions.kubeconfig && (
                <Button leftSection={<IconKey size={16} />} onClick={() => setDialog('kubeconfig')} disabled={!features}>
                  Kubeconfig
                </Button>
              )}
              {actions.extend && (
                <Button variant="default" leftSection={<IconClockPlus size={16} />} onClick={() => setDialog('extend')}>
                  Extend
                </Button>
              )}
              {actions.delete && (
                <Button variant="light" color="red" leftSection={<IconTrash size={16} />} onClick={() => setDialog('delete')}>
                  Delete
                </Button>
              )}
            </>
          )
        }
      />
      <Stack gap="lg">
        {(cluster.deleting || deleteRequested) && (
          <Alert color="orange" title="Deleting">
            The cluster and its workloads are being removed.
          </Alert>
        )}
        {expiring && !cluster.deleting && (
          <Alert color="yellow" title="Expires soon">
            {expiring.message}
          </Alert>
        )}
        {!cluster.own && !actions.kubeconfig && !cluster.deleting && (
          <Text size="sm" c="dimmed">
            This cluster belongs to {cluster.owner}. Only the owner can download its kubeconfig.
          </Text>
        )}
        <Card withBorder padding="md" data-testid="facts">
          <SimpleGrid cols={{ base: 1, xs: 2, md: 4 }} spacing="md">
            {facts.map(([label, value]) => (
              <div key={label} className="fc-break">
                <Text size="xs" c="dimmed">
                  {label}
                </Text>
                <Text size="sm">{value}</Text>
              </div>
            ))}
          </SimpleGrid>
        </Card>
        <Section title="Budget use">
          <Usage cluster={cluster} />
        </Section>
        <Section title="Conditions">
          {cluster.conditions.length ? (
            <Records label="Conditions" testId="condition-row" columns={CONDITIONS} rows={cluster.conditions} rowKey={(c) => c.type} />
          ) : (
            <Text size="sm" c="dimmed">
              No conditions yet.
            </Text>
          )}
        </Section>
        <Section title="Events">
          <Events name={cluster.name} interval={pollInterval(inTransition(cluster) ? [cluster] : [])} />
        </Section>
      </Stack>
      {dialog === 'extend' && actions.extend && <ExtendDialog cluster={cluster} onClose={close} />}
      {dialog === 'delete' && actions.delete && <DeleteDialog cluster={cluster} onClose={close} onDeleted={onDeleteRequested} />}
      {dialog === 'kubeconfig' && actions.kubeconfig && features && <KubeconfigDialog cluster={cluster} signin={features.signin} temporary={features.temporary} onClose={close} />}
    </>
  );
}

function ClusterView({ name }: { name: string }) {
  const cluster = useCluster(name);
  const [deleteRequested, setDeleteRequested] = useState(false);
  const gone = cluster.error instanceof ApiError && cluster.error.status === 404;
  if (gone) {
    return (
      <>
        <PageHeader back={{ label: 'Clusters', to: '/' }} title={deleteRequested ? 'Cluster deleted' : 'Cluster not found'} />
        <EmptyState
          title={deleteRequested ? `${name} is deleted` : 'There is no such cluster'}
          description={deleteRequested ? 'Its budget is free again.' : 'It does not exist, or you may not see it.'}
          action={
            <Button component={Link} to="/">
              Back to clusters
            </Button>
          }
        />
      </>
    );
  }
  if (cluster.isPending) return <Loading />;
  return (
    <QueryState query={cluster}>
      {() => (cluster.data ? <Detail cluster={cluster.data} deleteRequested={deleteRequested} onDeleteRequested={() => setDeleteRequested(true)} /> : null)}
    </QueryState>
  );
}

export default function ClusterPage() {
  const { name = '' } = useParams();
  return <ClusterView key={name} name={name} />;
}
