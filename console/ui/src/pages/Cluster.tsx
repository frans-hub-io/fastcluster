import { EmptyState, useMe } from '@franshub/ui-shell';
import { Alert, Anchor, Button, Card, Code, Group, Progress, SimpleGrid, Stack, Text, TextInput, Title } from '@mantine/core';
import { IconClockCheck, IconDownload, IconKey, IconTrash, IconUsersGroup } from '@tabler/icons-react';
import { useCallback, useState, type SyntheticEvent, type ReactNode } from 'react';
import { Link, useParams } from 'react-router';
import { ApiError, errorMessage } from '../api/client';
import { useCluster, useDeleteCluster, useEvents, useKeepCluster, useKubeconfig } from '../api/hooks';
import type { Cluster, Condition, EventList, RefusedField } from '../api/types';
import { CodeValue, CopyButton } from '../components/Copy';
import { Dialog } from '../components/Dialog';
import { Network } from '../components/Network';
import { OwnerDialog } from '../components/OwnerDialog';
import { PageHeader } from '../components/PageHeader';
import { PhaseBadge } from '../components/PhaseBadge';
import { Loading, QueryState } from '../components/QueryState';
import { Records, type Column } from '../components/Records';
import { managesRobots } from '../lib/access';
import { saveFile } from '../lib/download';
import { formatDateTime, formatRelative, ownerText } from '../lib/format';
import { applicationUrl, DOCS_URL } from '../lib/links';
import { percent } from '../lib/quantity';
import { inTransition, pollInterval } from '../lib/phase';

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

const REFUSED: Column<RefusedField>[] = [
  { label: 'Kind', render: (f) => <b>{f.kind}</b> },
  { label: 'Field', render: (f) => <Code className="fc-break">{f.field}</Code> },
  { label: 'Objects', render: (f) => f.count },
  { label: 'What to do', render: (f) => f.advice },
];

/** The names come from inside the cluster, so only one that the cluster can have becomes a link. */
function Applications({ cluster, applications }: { cluster: Cluster; applications: NonNullable<Cluster['applications']> }) {
  const { hostnames, count, domain } = applications;
  const more = count - hostnames.length;
  if (cluster.conditions.some((c) => c.type === 'RoutingReady' && c.status === 'False')) {
    return <Text size="sm">Applications cannot get an address now. The condition RoutingReady says why.</Text>;
  }
  if (!domain) {
    return <Text size="sm">The console does not know the domain for applications, so it shows no addresses. Ask your administrator.</Text>;
  }
  if (count <= 0) {
    return (
      <Text size="sm" c="dimmed" className="fc-break">
        No application has an address yet. Create an HTTPRoute with the parent shared in the namespace fastcluster and the host name {cluster.name} or a label, two dashes and {cluster.name}, directly below {domain}.
      </Text>
    );
  }
  return (
    <Card withBorder padding="md">
      <Stack gap={4} component="ul" className="fc-cards" aria-label="Application addresses">
        {hostnames.map((hostname) => {
          const url = applicationUrl(hostname, cluster.name, domain);
          return (
            <li key={hostname} className="fc-break" data-testid="application">
              {url ? (
                <Anchor href={url} target="_blank" rel="noopener noreferrer nofollow" size="sm" className="fc-touch-link">
                  {hostname}
                </Anchor>
              ) : (
                <Text size="sm">{hostname}</Text>
              )}
            </li>
          );
        })}
      </Stack>
      <Text size="xs" c="dimmed">
        {more > 0 && `And ${String(more)} more. `}The links open in a new tab and lead to what runs in this cluster. A new address can take two minutes to appear here.
      </Text>
    </Card>
  );
}

/** What the profile says about the network does not hold until the operator has applied it. */
function EgressProblem({ cluster }: { cluster: Cluster }) {
  if (cluster.egressApplied || cluster.deleting) return null;
  const condition = cluster.conditions.find((c) => c.type === 'EgressApplied');
  return (
    <Alert color="yellow" title="These rules are not fully in force" data-testid="egress-problem" className="fc-break">
      {condition ? `${condition.reason}${condition.message && `: ${condition.message}`}` : 'The host has not applied them yet.'}
    </Alert>
  );
}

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
            This deletes <b>{cluster.name}</b> and everything in it. It cannot be undone. The name stays reserved for its owner for seven days.
          </Text>
          {!cluster.own && (
            <Alert color="orange" title={cluster.ownerKind === 'User' ? 'This is not your cluster' : 'Other people use this cluster'}>
              It belongs to {cluster.ownerKind === 'Team' ? `the team ${cluster.owner}` : ownerText(cluster)}
              {cluster.ownerKind !== 'Team' && cluster.team && ` in the team ${cluster.team}`}.
            </Alert>
          )}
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

function Step({ title, children }: { title: string; children: ReactNode }) {
  return (
    <Stack gap="xs" component="section">
      <Title order={3} fz={16}>
        {title}
      </Title>
      {children}
    </Stack>
  );
}

function ConnectDialog({ cluster, onClose }: { cluster: Cluster; onClose: () => void }) {
  const kubeconfig = useKubeconfig(cluster.name);
  const robots = managesRobots(useMe().me);
  const file = `${cluster.name}.kubeconfig.yaml`;
  return (
    <Dialog title="Connect" onClose={onClose}>
      <Stack gap="lg">
        <Step title="1. Sign in with the program fastcluster">
          <Text size="sm">Install the program once. kubectl runs it to get a credential that is valid for ten minutes.</Text>
          <Anchor href={DOCS_URL} target="_blank" rel="noopener noreferrer" size="sm" className="fc-touch-link">
            How to install it (opens in a new tab)
          </Anchor>
          <CodeValue value={`fastcluster login --console ${window.location.origin}`} label="Command to sign in" copyLabel="Copy command" testId="login-command" />
        </Step>
        <Step title="2. Use the kubeconfig">
          <QueryState query={kubeconfig}>
            {() =>
              kubeconfig.data && (
                <Stack gap="sm" data-testid="kubeconfig-ready">
                  <Text size="sm">The file holds no secret. It works only for people and robots who may connect to this cluster.</Text>
                  <Group gap="xs">
                    <Button leftSection={<IconDownload size={16} />} onClick={() => saveFile(file, kubeconfig.data.kubeconfig)}>
                      Download file
                    </Button>
                    <CopyButton value={kubeconfig.data.kubeconfig} label="Copy kubeconfig" />
                  </Group>
                  <CodeValue value={`export KUBECONFIG=~/Downloads/${file}\nkubectl get pods --all-namespaces`} label="Commands to use the file" copyLabel="Copy commands" testId="kubeconfig-commands" />
                  <Text size="sm" c="dimmed">
                    Change the folder if your browser saved the file elsewhere.
                  </Text>
                </Stack>
              )
            }
          </QueryState>
        </Step>
        <Step title="In a pipeline or for an agent">
          <Text size="sm" data-testid="connect-robot">
            Nobody signs in there. Use the same file and set two variables: FC_CONSOLE to {window.location.origin} and FC_TOKEN to the token of a robot. The robot must own the cluster, and its token needs clusters:connect.
            {!robots && ' A lead of your team creates robots and their tokens.'}
          </Text>
          {robots && (
            <Anchor component={Link} to="/robots" size="sm" className="fc-touch-link">
              Open Robots
            </Anchor>
          )}
        </Step>
      </Stack>
    </Dialog>
  );
}

/** Who can connect, and how that changes: the first thing to know before showing a cluster to somebody. */
function Access({ cluster, onChange }: { cluster: Cluster; onChange: () => void }) {
  const { own, ownerKind, team } = cluster;
  const toTeam = cluster.actions.owner.includes('Team');
  const members = `everybody who may connect in the team ${team ?? ''}`;
  let who: string;
  if (ownerKind === 'Team') who = `${members.replace('e', 'E')} can connect.`;
  else if (ownerKind === 'Robot') who = `The robot ${cluster.owner} and ${members} can connect.`;
  else who = own ? 'Only you can connect.' : `Only ${cluster.owner} can connect.`;
  let how = '';
  if (own && toTeam && !team) how = 'To show the cluster to your colleagues, hand it over to one of your teams.';
  else if (own && toTeam) how = `To show the cluster to your colleagues, hand it over to the team ${team ?? ''}.`;
  else if (ownerKind !== 'User' && !cluster.actions.kubeconfig) how = 'You may not connect.';
  return (
    <Card withBorder padding="md" component="section" aria-label="Access" data-testid="access">
      <Group justify="space-between" gap="sm">
        <Stack gap={2} className="fc-header-text">
          <Text size="sm" fw={700} className="fc-break">
            {who}
          </Text>
          {how && (
            <Text size="sm" c="dimmed" className="fc-break">
              {how}
            </Text>
          )}
        </Stack>
        {cluster.actions.owner.length > 0 && (
          <Button variant="default" leftSection={<IconUsersGroup size={16} />} onClick={onChange}>
            {cluster.actions.owner.length === 1 && toTeam ? (team ? 'Hand over to the team' : 'Hand over to a team') : 'Change owner'}
          </Button>
        )}
      </Group>
    </Card>
  );
}

function EndFact({ cluster }: { cluster: Cluster }) {
  if (!cluster.expiresAt) return 'never';
  const why = cluster.expiryReason === 'Idle' ? `when nobody uses it for ${cluster.idleTimeout ?? 'a while'}` : `at its greatest age${cluster.maxAge ? `, ${cluster.maxAge}` : ''}`;
  return (
    <span data-testid="end">
      {formatDateTime(cluster.expiresAt)} ({formatRelative(cluster.expiresAt)}), {why}
    </span>
  );
}

function EndsSoon({ cluster, canKeep }: { cluster: Cluster; canKeep: boolean }) {
  const when = `${formatDateTime(cluster.expiresAt)} (${formatRelative(cluster.expiresAt)})`;
  const data = cluster.volumes === 'Delete' ? ' with all its data' : '';
  return (
    <Alert color="yellow" title="Ends soon" data-testid="ends-soon">
      {cluster.expiryReason === 'Idle'
        ? `Nobody uses this cluster. It is deleted${data} at ${when}. ${canKeep ? 'Keep it, or connect to it, and it stays.' : 'It stays when somebody who may use it keeps it or connects to it.'}`
        : `This cluster reaches its greatest age. It is deleted${data} at ${when}. Nothing moves this end, so copy what you still need.`}
    </Alert>
  );
}

function Detail({ cluster, deleteRequested, onDeleteRequested }: { cluster: Cluster; deleteRequested: boolean; onDeleteRequested: () => void }) {
  const [dialog, setDialog] = useState<'delete' | 'connect' | 'owner' | null>(null);
  const close = useCallback(() => setDialog(null), []);
  const actions = { ...cluster.actions, keep: cluster.actions.keep && Boolean(cluster.idleTimeout) };
  const keep = useKeepCluster(cluster.name);
  const facts: [string, ReactNode][] = [
    ['Owner', ownerText(cluster)],
    ['Profile', cluster.profile ?? '—'],
    ['Kubernetes', cluster.kubernetesVersion ?? '—'],
    ['Pod security', cluster.podSecurity ?? '—'],
    ['Created', formatDateTime(cluster.createdAt)],
    ['Team', cluster.team ?? 'none'],
    ['Last used', cluster.lastActivity ? formatRelative(cluster.lastActivity) : 'never'],
    ['Volumes on deletion', cluster.volumes === 'Delete' ? 'deleted' : 'kept'],
    ['Ends', <EndFact key="end" cluster={cluster} />],
    ['API endpoint', cluster.endpoint ?? '—'],
  ];
  return (
    <>
      <PageHeader
        back={{ label: 'Clusters', to: '/' }}
        title={cluster.name}
        badges={<PhaseBadge cluster={cluster} />}
        actions={
          (actions.kubeconfig || actions.keep || actions.delete) && (
            <>
              {actions.kubeconfig && (
                <Button leftSection={<IconKey size={16} />} onClick={() => setDialog('connect')}>
                  Connect
                </Button>
              )}
              {actions.keep && (
                <Button variant="default" leftSection={<IconClockCheck size={16} />} onClick={() => keep.mutate()} loading={keep.isPending}>
                  Keep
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
        {keep.isSuccess && !cluster.deleting && (
          <Text size="sm" role="status">
            Recorded that you still need this cluster. {cluster.expiresAt && `It now ends ${formatDateTime(cluster.expiresAt)}${cluster.expiryReason === 'Idle' ? ' if nobody uses it before' : ''}.`}
          </Text>
        )}
        {keep.isError && (
          <Alert color="red" title="Not recorded" role="alert">
            {errorMessage(keep.error)}
          </Alert>
        )}
        {(cluster.deleting || deleteRequested) && (
          <Alert color="orange" title="Deleting">
            The cluster and its workloads are being removed.
          </Alert>
        )}
        {cluster.expiring && !cluster.deleting && <EndsSoon cluster={cluster} canKeep={actions.keep} />}
        {!cluster.deleting && <Access cluster={cluster} onChange={() => setDialog('owner')} />}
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
        {cluster.refused.length > 0 && (
          <Section title="Refused by the host" testId="refused">
            <Text size="sm">The cluster has these objects, but the host does not take them because of the field. Change a Pod in the object that creates it, such as its Deployment.</Text>
            <Records label="Refused fields" testId="refused-row" columns={REFUSED} rows={cluster.refused} rowKey={(f) => `${f.kind} ${f.field}`} />
          </Section>
        )}
        {cluster.applications && (
          <Section title="Application addresses" testId="applications">
            <Applications cluster={cluster} applications={cluster.applications} />
          </Section>
        )}
        {cluster.egress && (
          <Section title="Network">
            <EgressProblem cluster={cluster} />
            <Network egress={cluster.egress} routing={{ gateway: cluster.applications ? 'Shared' : 'None' }} />
          </Section>
        )}
        <Section title="Budget use">
          <Usage cluster={cluster} />
          <Text size="xs" c="dimmed">
            The sum of the limits of running Pods and of requested storage. It is not a measurement.
          </Text>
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
      {dialog === 'delete' && actions.delete && <DeleteDialog cluster={cluster} onClose={close} onDeleted={onDeleteRequested} />}
      {dialog === 'owner' && cluster.actions.owner.length > 0 && <OwnerDialog clusters={[cluster]} onClose={close} />}
      {dialog === 'connect' && actions.kubeconfig && <ConnectDialog cluster={cluster} onClose={close} />}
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
