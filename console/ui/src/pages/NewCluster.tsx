import { ErrorState, useCan } from '@franshub/ui-shell';
import { Alert, Anchor, Button, Card, Group, Radio, SegmentedControl, Select, SimpleGrid, Stack, Table, Text, TextInput } from '@mantine/core';
import { useState, type SyntheticEvent } from 'react';
import { Link, useNavigate, useSearchParams } from 'react-router';
import { errorMessage } from '../api/client';
import { useConsoleMe, useCreateCluster, useProfiles, useTeams } from '../api/hooks';
import type { Profile, ProfileList, Quota, Team } from '../api/types';
import { Network } from '../components/Network';
import { PageHeader } from '../components/PageHeader';
import { QueryState } from '../components/QueryState';
import { AskAdministrator } from '../components/Support';
import { useAnywhere } from '../lib/access';
import { after, blockers } from '../lib/budget';
import { clusterNameError } from '../lib/names';
import { addressText, networkText } from '../lib/network';

type Limits = Pick<Quota, 'limit' | 'granted' | 'remaining'>;

/** What one quota has left now and with the chosen profile. */
function Remaining({ title, quota, profile }: { title: string; quota: Limits; profile: Profile | undefined }) {
  const { limit, granted, remaining } = quota;
  const next = profile && after(quota, profile);
  const rows = [
    ['clusters', 'Clusters', remaining.clusters, granted.clusters, limit.clusters],
    ['cpu', 'CPU', remaining.cpu, granted.cpu, limit.cpu],
    ['memory', 'Memory', remaining.memory, granted.memory, limit.memory],
    ['storage', 'Storage', remaining.storage, granted.storage, limit.storage],
  ] as const;
  return (
    <Card withBorder padding="md" data-testid="remaining">
      <Text fw={700} component="h2" mb={4}>
        {title}
      </Text>
      <Table fz="sm" horizontalSpacing={6} aria-label={title}>
        <Table.Thead>
          <Table.Tr>
            <Table.Th>Limit</Table.Th>
            <Table.Th>Left now</Table.Th>
            {next && <Table.Th>Left after</Table.Th>}
          </Table.Tr>
        </Table.Thead>
        <Table.Tbody>
          {rows.map(([key, label, left, taken, max]) => {
            const row = next?.find((r) => r.key === key);
            return (
              <Table.Tr key={key}>
                <Table.Th scope="row" fw={400}>
                  {label}
                  <Text size="xs" c="dimmed">
                    {taken} of {max} granted
                  </Text>
                </Table.Th>
                <Table.Td>{left}</Table.Td>
                {row && (
                  <Table.Td>
                    <Text size="sm" fw={700} c={row.fits ? undefined : 'var(--fh-semantic-danger-fg)'}>
                      {row.after}
                    </Text>
                  </Table.Td>
                )}
              </Table.Tr>
            );
          })}
        </Table.Tbody>
      </Table>
    </Card>
  );
}

function summary(p: Profile): string {
  const b = p.budget;
  return `${b.cpu} CPU · ${b.memory} memory · ${b.storage} storage · ${String(b.pods)} pods · ends after ${p.maxAge}${p.idleTimeout ? `, or ${p.idleTimeout} without use` : ''}`;
}

/** A team name cannot have a slash. */
const NO_TEAM = '/none';

function Form({ list, teams, personal }: { list: ProfileList; teams: Team[]; personal: boolean }) {
  const navigate = useNavigate();
  const create = useCreateCluster();
  // The form of `Create another like this`. Only a choice that this person has is taken over.
  const [params] = useSearchParams();
  const like = params.get('like');
  const wantedTeam = params.get('team');
  const [chosenTeam, setChosenTeam] = useState<string | null>(() => (teams.some((t) => t.name === wantedTeam) ? wantedTeam : like && !wantedTeam && personal ? NO_TEAM : null));
  const team = teams.find((t) => t.name === chosenTeam);
  const undecided = teams.length > 0 && !team && chosenTeam !== NO_TEAM;
  const [shared, setShared] = useState(params.get('for') === 'team');
  const forTeam = !!team && shared;
  const why = (p: Profile) => [...(forTeam ? [] : blockers(p, list.remaining)), ...(team ? blockers(p, team.quota.remaining, team.name) : [])];
  const firstFit = list.items.find((p) => why(p).length === 0);
  const [chosen, setChosen] = useState<string | null>(params.get('profile'));
  const profile = list.items.find((p) => p.name === chosen) ?? firstFit;
  const missing = like && !list.items.some((p) => p.name === params.get('profile'));
  const [name, setName] = useState('');
  const [version, setVersion] = useState<string | null>(params.get('version'));
  const versionValue = version && profile?.versions.includes(version) ? version : (profile?.versions[0] ?? null);
  const nameProblem = clusterNameError(name);
  const blocked = profile ? why(profile) : [];
  const ready = !!profile && blocked.length === 0 && !nameProblem && !undecided;

  const submit = (e: SyntheticEvent) => {
    e.preventDefault();
    if (!ready || create.isPending) return;
    create.mutate(
      { name, profile: profile.name, ...(team ? { team: team.name } : {}), ...(forTeam ? { owner: { kind: 'Team' as const } } : {}), ...(versionValue ? { kubernetesVersion: versionValue } : {}) },
      { onSuccess: (c) => void navigate(`/clusters/${encodeURIComponent(c.name)}`) },
    );
  };

  return (
    <Stack gap="md" maw={760}>
      {like && (
        <Text size="sm" className="fc-break" data-testid="like">
          The settings of {like} are chosen. Its data and its applications are not copied.
          {missing && ' Its profile is not offered any more, so choose another one.'}
          {wantedTeam && !teams.some((t) => t.name === wantedTeam) && ` You may not create clusters in the team ${wantedTeam}, so choose another one.`}
        </Text>
      )}
      {teams.length > 0 && (
        <Select
          label="Team"
          description={personal ? 'The cluster counts against the limit of its team. The team cannot change later. A cluster without one can get one when you hand it over.' : 'You create clusters in a team only. It cannot change later.'}
          placeholder="Choose"
          data={[...(personal ? [{ value: NO_TEAM, label: 'No team' }] : []), ...teams.map((t) => t.name)]}
          value={undecided ? null : (team?.name ?? NO_TEAM)}
          required
          onChange={(v) => (setChosenTeam(v), create.reset())}
          allowDeselect={false}
        />
      )}
      {team && (
        <Stack gap={4}>
          <Text size="sm" fw={500} id="owner-label">
            Who uses it
          </Text>
          <SegmentedControl
            aria-labelledby="owner-label"
            value={shared ? 'team' : 'me'}
            onChange={(v) => (setShared(v === 'team'), create.reset())}
            data={[
              { value: 'me', label: 'Only me' },
              { value: 'team', label: 'The team' },
            ]}
            w={{ base: '100%', sm: 320 }}
          />
          <Text size="xs" c="dimmed" className="fc-break">
            {shared
              ? `The team ${team.name} owns it. Everybody who may connect there has full access and can delete it. It does not count against you.`
              : `You own it and only you can connect. You can hand it over to the team ${team.name} later.`}
          </Text>
        </Stack>
      )}
      <SimpleGrid cols={{ base: 1, sm: team && !forTeam ? 2 : 1 }} spacing="md">
        {!forTeam && <Remaining title="Your remaining budget" quota={{ limit: list.limits, granted: list.used, remaining: list.remaining }} profile={profile} />}
        {team && <Remaining title={`Remaining budget of ${team.name}`} quota={team.quota} profile={profile} />}
      </SimpleGrid>
      <Text size="xs" c="dimmed">
        A cluster that is being deleted counts until it is gone.
      </Text>
      {!firstFit && (
        <Alert color="yellow" title={forTeam ? 'No profile fits the budget of the team' : team ? 'No profile fits both budgets' : 'No profile fits your remaining budget'}>
          <AskAdministrator>{team ? 'Delete a cluster, choose another team, or ask your administrator for more.' : 'Delete a cluster to free budget, or ask your administrator for more.'}</AskAdministrator>
        </Alert>
      )}
      <form onSubmit={submit} noValidate>
        <Stack gap="md">
          <Radio.Group label="Profile" value={profile?.name ?? ''} onChange={(v) => setChosen(v)}>
            <Stack gap="xs" mt={6}>
              {list.items.map((p) => {
                const reasons = why(p);
                return (
                  <Radio.Card key={p.name} value={p.name} disabled={reasons.length > 0} p="sm" data-testid={`profile-${p.name}`}>
                    <Group wrap="nowrap" align="flex-start" gap="sm">
                      <Radio.Indicator disabled={reasons.length > 0} />
                      <div className="fc-break">
                        <Text fw={700}>{p.name}</Text>
                        <Text size="sm">{p.description}</Text>
                        <Text size="xs" c="dimmed">
                          {summary(p)}
                        </Text>
                        <Text size="xs" c="dimmed">
                          Pod security: {p.podSecurity} · {p.storageClasses.length ? `storage classes: ${p.storageClasses.map((c) => c.name).join(', ')}` : 'no volumes'}
                        </Text>
                        <Text size="xs" c="dimmed">
                          {networkText(p)} {addressText(p)}
                        </Text>
                        {reasons.map((w) => (
                          <Text key={w} size="sm" c="var(--fh-semantic-warning-fg)">
                            Not available: {w}
                          </Text>
                        ))}
                      </div>
                    </Group>
                  </Radio.Card>
                );
              })}
            </Stack>
          </Radio.Group>
          <TextInput
            label="Name"
            description={`Lowercase letters, digits and dashes. Unique for the whole installation.${profile?.routing.gateway === 'Shared' ? ' It is part of the address of every application.' : ''}`}
            value={name}
            onChange={(e) => (setName(e.currentTarget.value), create.reset())}
            error={name && nameProblem}
            autoComplete="off"
            autoCapitalize="none"
            spellCheck={false}
            required
          />
          {profile && profile.versions.length > 0 && (
            <Select label="Kubernetes version" data={profile.versions} value={versionValue} onChange={setVersion} allowDeselect={false} />
          )}
          {profile && <Network egress={profile.egress} routing={profile.routing} />}
          {profile && (
            <Text size="sm" data-testid="lifetime">
              The cluster is deleted {profile.maxAge} after it is created{profile.idleTimeout && `, or earlier when nobody uses it for ${profile.idleTimeout}`}. {profile.volumes === 'Delete' ? 'Its volumes and all data are deleted with it.' : 'Its volumes are kept.'}
            </Text>
          )}
          {create.isError && (
            <Alert color="red" title="The cluster was not created" role="alert">
              {errorMessage(create.error)}
            </Alert>
          )}
          <Group gap="xs">
            <Button type="submit" disabled={!ready} loading={create.isPending}>
              Create cluster
            </Button>
            <Button variant="default" component={Link} to="/">
              Cancel
            </Button>
          </Group>
        </Stack>
      </form>
    </Stack>
  );
}

function Refused({ title, message }: { title: string; message: string }) {
  return (
    <Stack gap="sm">
      <ErrorState title={title} message={message} />
      <AskAdministrator />
      <Anchor component={Link} to="/about" size="sm" className="fc-touch-link">
        Your groups and roles
      </Anchor>
    </Stack>
  );
}

export default function NewClusterPage() {
  const personal = useCan('clusters:create');
  const allowed = useAnywhere('clusters:create');
  const teams = useTeams(allowed);
  const me = useConsoleMe();
  const profiles = useProfiles(allowed);
  let body;
  if (!allowed) body = <Refused title="You cannot create clusters" message="Your role does not include clusters:create." />;
  else if (me.data && !me.data.ownerSupported) body = <Refused title="You cannot own a cluster" message="Your user name has characters that a cluster owner cannot have." />;
  else body = (
      <QueryState query={teams}>
        {() => <QueryState query={profiles}>{() => {
          const mine = teams.data?.items.filter((t) => t.create) ?? [];
          if (!profiles.data) return null;
          if (profiles.data.requireTeam && mine.length === 0) return <Refused title="You need a team" message="Every cluster belongs to a team here, and you may create clusters in none." />;
          return <Form list={profiles.data} teams={mine} personal={personal && !profiles.data.requireTeam} />;
        }}</QueryState>}
      </QueryState>
    );
  return (
    <>
      <PageHeader back={{ label: 'Clusters', to: '/' }} title="New cluster" />
      {body}
    </>
  );
}
