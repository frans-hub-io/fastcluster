import { EmptyState, useMe } from '@franshub/ui-shell';
import { Alert, Anchor, Button, Card, Group, Stack, Text, Title } from '@mantine/core';
import { notifications } from '@mantine/notifications';
import { useState, type ReactNode } from 'react';
import { Link, useParams } from 'react-router';
import { errorMessage } from '../api/client';
import { useClusters, useEnableAccount, useEndAccess, usePeople, useReleaseName } from '../api/hooks';
import type { Cluster, EndedAccess, LocalAccount } from '../api/types';
import { DisableDialog, GroupsDialog, ResetPasswordDialog } from '../components/AccountDialogs';
import { BlockedSignIn } from '../components/BlockedSignIn';
import { Dialog } from '../components/Dialog';
import { OwnerDialog } from '../components/OwnerDialog';
import { PageHeader } from '../components/PageHeader';
import { QueryState } from '../components/QueryState';
import { Groups } from '../components/Groups';
import { managesPeople } from '../lib/access';
import { formatDateTime, formatRelative } from '../lib/format';

const count = (n: number, one: string) => `${String(n)} ${one}${n === 1 ? '' : 's'}`;

function EndAccessDialog({ name, local, robotTokens, onClose }: { name: string; local: boolean; robotTokens: number; onClose: () => void }) {
  const end = useEndAccess();
  const ended = ({ robotTokens: revoked }: EndedAccess) => {
    const robots = [...new Set(revoked.map((t) => `${t.robot.team}/${t.robot.name}`))];
    if (robots.length) notifications.show({ color: 'yellow', autoClose: false, message: `These robots lost a token: ${robots.join(', ')}` });
    onClose();
  };
  return (
    <Dialog title="End the access" onClose={onClose}>
      <Stack gap="sm">
        <Text size="sm" className="fc-break">
          <b>{name}</b> is signed out of every browser, and all their tokens are revoked. A connection to a cluster that is in use now ends within ten minutes. Their clusters and the robots stay.
        </Text>
        {robotTokens > 0 && (
          <Alert color="yellow" title={`${count(robotTokens, 'token')} of robots ${robotTokens === 1 ? 'ends' : 'end'} too`}>
            This person created {robotTokens === 1 ? 'it' : 'them'} and can know the value. A pipeline that uses one stops until somebody creates a new token on the page Robots.
          </Alert>
        )}
        <Alert color="yellow">{local ? 'The person can sign in again at once. To prevent that, disable the account.' : 'A person who is not disabled at the identity provider can sign in again at once.'}</Alert>
        {end.isError && (
          <Alert color="red" title="The access has not ended completely" role="alert">
            {errorMessage(end.error)}
          </Alert>
        )}
        <Group justify="flex-end" gap="xs">
          <Button variant="default" onClick={onClose}>
            Cancel
          </Button>
          <Button color="red" loading={end.isPending} onClick={() => end.mutate(name, { onSuccess: ended })}>
            End access
          </Button>
        </Group>
      </Stack>
    </Dialog>
  );
}

function ReleaseDialog({ name, local, onClose }: { name: string; local: boolean; onClose: () => void }) {
  const release = useReleaseName();
  return (
    <Dialog title={local ? 'Delete the account' : 'Release the user name'} onClose={onClose}>
      <Stack gap="sm">
        <Text size="sm" className="fc-break">
          {local ? (
            <>
              This deletes the account <b>{name}</b> with its sessions and tokens, also those that the person created for robots. Another person can get the name after that.
            </>
          ) : (
            <>
              The next account that signs in as <b>{name}</b> gets the name. The sessions and tokens of the account that has it now end.
            </>
          )}
        </Text>
        {release.isError && (
          <Alert color="red" title={local ? 'Not deleted' : 'Not released'} role="alert">
            {errorMessage(release.error)}
          </Alert>
        )}
        <Group justify="flex-end" gap="xs">
          <Button variant="default" onClick={onClose}>
            Cancel
          </Button>
          <Button color="red" loading={release.isPending} onClick={() => release.mutate(name, { onSuccess: onClose })}>
            {local ? 'Delete account' : 'Release name'}
          </Button>
        </Group>
      </Stack>
    </Dialog>
  );
}

function Step({ title, action, children }: { title: string; action?: ReactNode; children: ReactNode }) {
  return (
    <Card withBorder padding="md" component="section">
      <Group justify="space-between" align="flex-start" gap="sm">
        <Stack gap={6} className="fc-header-text">
          <Title order={2} fz={18}>
            {title}
          </Title>
          {children}
        </Stack>
        {action}
      </Group>
    </Card>
  );
}

function oneTime({ passwordUntil: until }: LocalAccount) {
  if (until && Date.parse(until) <= Date.now()) return 'The one-time password does not work any more. Reset the password to give the person a new one.';
  return `The person has a one-time password and chooses their own at the next sign-in.${until ? ` It works until ${formatDateTime(until)}.` : ''}`;
}

function AccountStep({ name, account, known, robotTokens }: { name: string; account: LocalAccount; known: string[]; robotTokens: number }) {
  const enable = useEnableAccount();
  const [open, setOpen] = useState<'password' | 'groups' | 'disable' | null>(null);
  const close = () => setOpen(null);
  return (
    <Step title="1. Account">
      <Text size="sm" data-testid="local-account">
        {account.disabled
          ? 'This local account is disabled: the person cannot sign in.'
          : account.mustChangePassword
            ? oneTime(account)
            : 'The person signs in with a name and a password. When they leave, disable the account first.'}{' '}
        {account.lastSignInAt ? `Last sign-in ${formatRelative(account.lastSignInAt)}.` : 'Nobody has signed in with it yet.'}
      </Text>
      <BlockedSignIn name={name} blocks={account.blocked} />
      {!account.access && <Alert color="yellow">No access rule gives a role to this name or to one of its groups, so the person cannot sign in.</Alert>}
      <div>
        <Text size="xs" c="dimmed">
          Groups
        </Text>
        <Groups groups={account.groups} />
      </div>
      {enable.isError && (
        <Alert color="red" title="Not enabled" role="alert">
          {errorMessage(enable.error)}
        </Alert>
      )}
      <Group gap="xs">
        <Button variant="default" onClick={() => setOpen('groups')}>
          Change groups
        </Button>
        <Button variant="default" onClick={() => setOpen('password')}>
          Reset password
        </Button>
        {account.disabled ? (
          <Button variant="default" loading={enable.isPending} onClick={() => enable.mutate(name)}>
            Enable
          </Button>
        ) : (
          <Button color="red" variant="light" onClick={() => setOpen('disable')}>
            Disable
          </Button>
        )}
      </Group>
      {open === 'groups' && <GroupsDialog name={name} groups={account.groups} known={known} onClose={close} />}
      {open === 'password' && <ResetPasswordDialog name={name} disabled={account.disabled} onClose={close} onDisable={() => setOpen('disable')} />}
      {open === 'disable' && <DisableDialog name={name} robotTokens={robotTokens} onClose={close} />}
    </Step>
  );
}

function Steps({ name }: { name: string }) {
  const people = usePeople();
  const clusters = useClusters();
  const [ending, setEnding] = useState(false);
  const [releasing, setReleasing] = useState(false);
  const [giving, setGiving] = useState<Cluster[] | null>(null);
  const person = people.data?.items.find((p) => p.name === name);
  const local = person?.local ?? null;
  const sessions = person?.sessions ?? 0;
  const tokens = person?.tokens ?? 0;
  const robotTokens = person?.robotTokens ?? 0;
  const access = sessions + tokens + robotTokens > 0;
  const owned = clusters.data?.items.filter((c) => c.ownerKind === 'User' && c.owner === name && !c.deleting) ?? [];
  return (
    <Stack gap="md">
      <Text size="sm">When a person leaves, do these steps in this order.</Text>
      <QueryState query={people}>
        {() =>
          local ? (
            <AccountStep name={name} account={local} known={people.data?.groups ?? []} robotTokens={robotTokens} />
          ) : (
            <Step title="1. Identity provider">
              <Text size="sm">Disable the person there first. Otherwise they can sign in to the console again. Alone, this ends their access within an hour.</Text>
            </Step>
          )
        }
      </QueryState>
      <QueryState query={people}>
        {() => (
          <Step
            title="2. Sessions and tokens"
            action={
              access && (
                <Button color="red" variant="light" onClick={() => setEnding(true)}>
                  End access
                </Button>
              )
            }
          >
            <Text size="sm" data-testid="access-left">
              {access ? `${count(sessions, 'browser session')} and ${count(tokens, 'active token')}.` : 'No browser session and no active token.'}
              {robotTokens > 0 && ` Also ${count(robotTokens, 'active token')} of robots that this person created.`}
            </Text>
          </Step>
        )}
      </QueryState>
      <QueryState query={clusters}>
        {() => (
          <Step
            title="3. Clusters"
            action={
              owned.length > 1 && (
                <Button variant="default" onClick={() => setGiving(owned)}>
                  Hand over all
                </Button>
              )
            }
          >
            <Text size="sm">{owned.length ? 'Hand them to the team or to another person. Until then nobody else can connect to them.' : 'This person owns no cluster.'}</Text>
            {owned.map((c) => (
              <Group key={c.name} justify="space-between" gap="xs" data-testid="owned-cluster">
                <div className="fc-break">
                  <Anchor component={Link} to={`/clusters/${encodeURIComponent(c.name)}`} fw={700} size="sm" className="fc-touch-link">
                    {c.name}
                  </Anchor>
                  <Text size="xs" c="dimmed">
                    {c.team ? `Team ${c.team}` : 'No team'}
                  </Text>
                </div>
                {c.actions.owner.length > 0 && (
                  <Button variant="default" onClick={() => setGiving([c])} aria-label={`Change owner of ${c.name}`}>
                    Change owner
                  </Button>
                )}
              </Group>
            ))}
          </Step>
        )}
      </QueryState>
      <QueryState query={people}>
        {() => (
          <Step
            title={local ? '4. Delete the account' : '4. User name'}
            action={
              person?.account && (
                <Button variant="default" disabled={!clusters.data || owned.length > 0} onClick={() => setReleasing(true)}>
                  {local ? 'Delete account' : 'Release name'}
                </Button>
              )
            }
          >
            <Text size="sm" data-testid="account">
              {local
                ? 'This frees the name for another person. It needs all clusters handed over. A disabled account can also stay.'
                : person?.account
                ? 'The name belongs to the account of this person. Release it only when somebody else gets the same name. That needs all clusters handed over.'
                : 'No account holds this name.'}
            </Text>
          </Step>
        )}
      </QueryState>
      {releasing && <ReleaseDialog name={name} local={!!local} onClose={() => setReleasing(false)} />}
      {ending && <EndAccessDialog name={name} local={!!local} robotTokens={robotTokens} onClose={() => setEnding(false)} />}
      {giving && <OwnerDialog clusters={giving} onClose={() => setGiving(null)} />}
    </Stack>
  );
}

export default function PersonPage() {
  const { name = '' } = useParams();
  const allowed = managesPeople(useMe().me);
  return (
    <>
      <PageHeader back={{ label: 'People', to: '/people' }} title={name} />
      {allowed ? <Steps key={name} name={name} /> : <EmptyState title="Not available" description="Only an administrator can open this page." />}
    </>
  );
}
