import { EmptyState, useCan } from '@franshub/ui-shell';
import { Alert, Anchor, Button, Card, Code, Group, Progress, SimpleGrid, Stack, Text, TextInput, Title } from '@mantine/core';
import { IconChevronRight, IconClockCheck, IconCopyPlus, IconKey, IconTrash, IconUsersGroup } from '@tabler/icons-react';
import { useCallback, useState, type SyntheticEvent, type ReactNode } from 'react';
import { Link, useParams, useSearchParams } from 'react-router';
import { ApiError, errorMessage } from '../api/client';
import { useCluster, useDeleteCluster, useEvents, useKeepCluster } from '../api/hooks';
import type { Cluster, Condition, EventList, RefusedField } from '../api/types';
import { ConnectDialog } from '../components/ConnectDialog';
import { CodeValue, CopyButton } from '../components/Copy';
import { Dialog } from '../components/Dialog';
import { Health } from '../components/Health';
import { Network } from '../components/Network';
import { OwnerDialog } from '../components/OwnerDialog';
import { PageHeader } from '../components/PageHeader';
import { PhaseBadge } from '../components/PhaseBadge';
import { Loading, QueryState } from '../components/QueryState';
import { Records, type Column } from '../components/Records';
import { AskAdministrator } from '../components/Support';
import { Timeline } from '../components/Timeline';
import { useAnywhere } from '../lib/access';
import { NEARLY_FULL } from '../lib/attention';
import { formatDateTime, formatRelative, ownerText } from '../lib/format';
import { againPath, applicationUrl } from '../lib/links';
import { percent, readable } from '../lib/quantity';
import { pollInterval } from '../lib/phase';
import { kubeconfigCommand } from '../lib/snippets';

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
      <Stack gap="sm">
        {rows.map(([label, used, total]) => {
          const share = percent(used, total);
          return (
            <div key={label} className="fc-break">
              <Group justify="space-between" gap="xs">
                <Text size="sm">{label}</Text>
                <Text size="sm" c="dimmed">
                  {used ? readable(used) : 'not reported'} of {total ? readable(total) : '—'}
                </Text>
              </Group>
              <Progress value={share ?? 0} aria-label={`${label} used, percent`} mt={4} color={share !== null && share >= NEARLY_FULL ? 'orange' : undefined} />
              {share !== null && share >= NEARLY_FULL && (
                <Text size="xs" c="var(--fh-semantic-warning-fg)" mt={2}>
                  Nearly full. The host refuses what goes above it.
                </Text>
              )}
            </div>
          );
        })}
        <Text size="xs" c="dimmed">
          The sum of the limits of running Pods and of requested storage. It is not a measurement. The budget comes from the profile; for more, create a cluster with a larger one.
        </Text>
      </Stack>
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
const FIRST_ADDRESSES = 4;

function Applications({ cluster, applications }: { cluster: Cluster; applications: NonNullable<Cluster['applications']> }) {
  const { hostnames, count, domain } = applications;
  const [all, setAll] = useState(false);
  const more = count - hostnames.length;
  if (cluster.conditions.some((c) => c.type === 'RoutingReady' && c.status === 'False')) {
    return <Text size="sm">Applications cannot get an address now. The health of the cluster says why.</Text>;
  }
  if (!domain) {
    return <AskAdministrator>The console does not know the domain for applications, so it shows no addresses. Ask your administrator.</AskAdministrator>;
  }
  if (count <= 0) {
    return (
      <Text size="sm" c="dimmed" className="fc-break">
        No application has an address yet. Create an HTTPRoute with the parent shared in the namespace fastcluster and the host name {cluster.name} or a label, two dashes and {cluster.name}, directly below {domain}.
      </Text>
    );
  }
  const shown = all ? hostnames : hostnames.slice(0, FIRST_ADDRESSES);
  return (
    <>
      <ul className="fc-cards" aria-label="Application addresses">
        {shown.map((hostname) => {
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
      </ul>
      {hostnames.length > FIRST_ADDRESSES && (
        <Button variant="subtle" onClick={() => setAll(!all)} aria-expanded={all} style={{ alignSelf: 'flex-start' }}>
          {all ? 'Show fewer' : `Show ${String(hostnames.length)} addresses`}
        </Button>
      )}
      <Text size="xs" c="dimmed">
        {more > 0 && `And ${String(more)} more. `}The links open in a new tab. A new address can take two minutes to appear.
      </Text>
    </>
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
    <Stack gap="xs" data-testid="access" className="fc-break">
      <Text size="sm">
        <b>{who}</b> {how && <span className="fc-dimmed">{how}</span>}
      </Text>
      {cluster.actions.owner.length > 0 && (
        <Button variant="default" leftSection={<IconUsersGroup size={16} />} onClick={onChange} style={{ alignSelf: 'flex-start' }}>
          {cluster.actions.owner.length === 1 && toTeam ? (team ? 'Hand over to the team' : 'Hand over to a team') : 'Change owner'}
        </Button>
      )}
    </Stack>
  );
}

function Use({ cluster, onConnect, onChange }: { cluster: Cluster; onConnect: () => void; onChange: () => void }) {
  const { applications: apps, actions, endpoint } = cluster;
  return (
    <Stack gap="md">
      {actions.kubeconfig && endpoint && (
        <Stack gap={6}>
          <CodeValue value={kubeconfigCommand(cluster.name)} label="Command to add the cluster to kubectl" copyLabel="Copy command" testId="kubeconfig-command" />
          <Anchor component="button" type="button" size="sm" className="fc-touch-link" onClick={onConnect}>
            First time, a pipeline or an agent
          </Anchor>
        </Stack>
      )}
      <div className="fc-break">
        <Text size="xs" c="dimmed">
          API endpoint
        </Text>
        {endpoint ? (
          <Group gap="xs" justify="space-between">
            <Text size="sm" className="fc-break" data-testid="endpoint">
              {endpoint}
            </Text>
            <CopyButton value={endpoint} label="Copy endpoint" />
          </Group>
        ) : (
          <Text size="sm">It comes when the control plane runs.</Text>
        )}
      </div>
      {apps && (
        <Stack gap={2} className="fc-break" data-testid="applications">
          <Text size="xs" c="dimmed">
            Applications
          </Text>
          <Applications cluster={cluster} applications={apps} />
        </Stack>
      )}
      <Access cluster={cluster} onChange={onChange} />
    </Stack>
  );
}

function End({ cluster, canKeep, keep }: { cluster: Cluster; canKeep: boolean; keep: ReturnType<typeof useKeepCluster> }) {
  const { expiresAt, expiryReason, idleTimeout, maxAge, volumes, lastActivity } = cluster;
  const idle = expiryReason === 'Idle';
  if (!expiresAt) {
    return (
      <Text size="sm" data-testid="end">
        Never. It has no lifetime, so somebody has to delete it.
      </Text>
    );
  }
  return (
    <Stack gap="xs" className="fc-break">
      <div data-testid="end">
        <Text fw={700} component="span">
          {formatRelative(expiresAt)}
        </Text>{' '}
        <Text size="sm" component="span">
          {formatDateTime(expiresAt)}, {idle ? `when nobody uses it for ${idleTimeout ?? 'a while'}` : `at its greatest age${maxAge ? `, ${maxAge}` : ''}`}
        </Text>
      </div>
      {cluster.expiring && (
        <Alert color="yellow" title="Ends soon" data-testid="ends-soon">
          {idle
            ? `Nobody uses this cluster. ${canKeep ? 'Keep it, or connect to it, and it stays.' : 'It stays when somebody who may use it keeps it or connects to it.'}`
            : 'This cluster reaches its greatest age. Nothing moves this end, so copy what you still need.'}
        </Alert>
      )}
      <Text size="sm">
        {volumes === 'Delete' ? 'Its volumes and all its data are deleted with it.' : 'Its volumes are kept on the host.'}
        {!cluster.expiring && idle && ' A kubectl command or Keep moves this end, at most to its greatest age.'}
      </Text>
      <Text size="sm" c="dimmed">
        Last used: {lastActivity ? formatRelative(lastActivity) : 'never'}
      </Text>
      {canKeep && (
        <Button variant="default" leftSection={<IconClockCheck size={16} />} onClick={() => keep.mutate()} loading={keep.isPending} style={{ alignSelf: 'flex-start' }}>
          Keep
        </Button>
      )}
      {keep.isSuccess && (
        <Text size="sm" role="status">
          Recorded that you still need this cluster.
        </Text>
      )}
      {keep.isError && (
        <Alert color="red" title="Not recorded" role="alert">
          {errorMessage(keep.error)}
        </Alert>
      )}
    </Stack>
  );
}

function Answer({ title, children, testId }: { title: string; children: ReactNode; testId: string }) {
  return (
    <Card withBorder padding="md" component="section" aria-label={title} data-testid={testId}>
      <Stack gap="sm">
        <Title order={2} fz={16}>
          {title}
        </Title>
        {children}
      </Stack>
    </Card>
  );
}

/** Closed at first, and read from the server only when somebody opens it. */
function Raw({ cluster, interval }: { cluster: Cluster; interval: number }) {
  const [open, setOpen] = useState(false);
  return (
    <details onToggle={(e) => setOpen(e.currentTarget.open)} data-testid="raw">
      <summary className="fc-summary">
        <IconChevronRight size={18} className="fc-chevron" aria-hidden />
        <Text fw={700}>Raw details: conditions and events</Text>
      </summary>
      {open && (
        <Stack gap="lg" mt="sm">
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
            <Events name={cluster.name} interval={interval} />
          </Section>
        </Stack>
      )}
    </details>
  );
}

function Detail({ cluster, deleteRequested, onDeleteRequested }: { cluster: Cluster; deleteRequested: boolean; onDeleteRequested: () => void }) {
  const [params, setParams] = useSearchParams();
  const [dialog, setDialog] = useState<'delete' | 'connect' | 'owner' | null>(params.has('connect') ? 'connect' : null);
  const close = useCallback(() => {
    setDialog(null);
    setParams({}, { replace: true });
  }, [setParams]);
  const administrator = useCan('clusters:admin');
  const auditor = useCan('audit:read');
  const again = useAnywhere('clusters:create') ? againPath(cluster) : null;
  const actions = { ...cluster.actions, keep: cluster.actions.keep && Boolean(cluster.idleTimeout) };
  const keep = useKeepCluster(cluster.name);
  const interval = pollInterval([cluster]);
  const facts: [string, ReactNode][] = [
    ['Owner', ownerText(cluster)],
    ['Team', cluster.team ?? 'none'],
    ['Profile', cluster.profile ?? '—'],
    ['Kubernetes', cluster.kubernetesVersion ?? '—'],
    ['Pod security', cluster.podSecurity ?? '—'],
    ['Created', formatDateTime(cluster.createdAt)],
    ['Greatest age', cluster.maxAge ?? 'none'],
    ['Volumes on deletion', cluster.volumes === 'Delete' ? 'deleted' : 'kept'],
  ];
  return (
    <>
      <PageHeader
        back={{ label: 'Clusters', to: '/' }}
        title={cluster.name}
        badges={<PhaseBadge cluster={cluster} />}
        actions={
          (actions.kubeconfig || actions.delete || again) && (
            <>
              {actions.kubeconfig && (
                <Button leftSection={<IconKey size={16} />} onClick={() => setDialog('connect')}>
                  Connect
                </Button>
              )}
              {again && (
                <Button variant="default" leftSection={<IconCopyPlus size={16} />} component={Link} to={again}>
                  Create another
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
        {!cluster.deleting && (
          <div className="fc-answers">
            <Answer title="Is it healthy" testId="health">
              <Health cluster={cluster} administrator={administrator} />
            </Answer>
            <Answer title="How to use it" testId="use">
              <Use cluster={cluster} onConnect={() => setDialog('connect')} onChange={() => setDialog('owner')} />
            </Answer>
            <Answer title="How full it is" testId="budget">
              <Usage cluster={cluster} />
            </Answer>
            <Answer title="When it ends" testId="lifetime">
              <End cluster={cluster} canKeep={actions.keep} keep={keep} />
            </Answer>
          </div>
        )}
        {cluster.refused.length > 0 && (
          <Section title="Refused by the host" testId="refused">
            <Text size="sm">The cluster has these objects, but the host does not take them because of the field. Change a Pod in the object that creates it, such as its Deployment.</Text>
            <Records label="Refused fields" testId="refused-row" columns={REFUSED} rows={cluster.refused} rowKey={(f) => `${f.kind} ${f.field}`} />
          </Section>
        )}
        <Section title="What has happened" testId="timeline">
          <Timeline cluster={cluster} interval={interval} auditor={auditor} />
        </Section>
        {cluster.egress && (
          <Section title="Network">
            <EgressProblem cluster={cluster} />
            <Network egress={cluster.egress} routing={{ gateway: cluster.applications ? 'Shared' : 'None' }} />
          </Section>
        )}
        <Section title="Settings">
          <Card withBorder padding="md" data-testid="facts">
            <SimpleGrid cols={{ base: 2, md: 4 }} spacing="md">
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
        </Section>
        <Raw cluster={cluster} interval={interval} />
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
