import { EmptyState, useMe } from '@franshub/ui-shell';
import { Alert, Anchor, Badge, Button, Card, Group, Select, Stack, Text, TextInput, Title } from '@mantine/core';
import { notifications } from '@mantine/notifications';
import { useQueryClient } from '@tanstack/react-query';
import { IconPlus, IconRobot } from '@tabler/icons-react';
import { useCallback, useState, type SyntheticEvent } from 'react';
import { Link } from 'react-router';
import { errorMessage } from '../api/client';
import { qk, robotTokensPath, useCreateRobot, useDeleteRobot, useInfo, useRobots } from '../api/hooks';
import type { Robot, Token } from '../api/types';
import { Dialog } from '../components/Dialog';
import { PageHeader } from '../components/PageHeader';
import { QueryState } from '../components/QueryState';
import { CreateTokenDialog, RevokeTokenDialog } from '../components/TokenDialogs';
import { managesRobots } from '../lib/access';
import { formatDateTime, formatRelative } from '../lib/format';
import { robotNameError, tokenDescriptionError } from '../lib/names';

function CreateRobotDialog({ teams, onClose }: { teams: string[]; onClose: () => void }) {
  const create = useCreateRobot();
  const [team, setTeam] = useState<string | null>(teams.length === 1 ? (teams[0] ?? null) : null);
  const [name, setName] = useState('');
  const [description, setDescription] = useState('');
  const nameProblem = robotNameError(name);
  const descriptionProblem = tokenDescriptionError(description);
  const submit = (e: SyntheticEvent) => {
    e.preventDefault();
    if (!team || nameProblem || descriptionProblem) return;
    const text = description.trim();
    create.mutate({ team, name, ...(text ? { description: text } : {}) }, { onSuccess: onClose });
  };
  return (
    <Dialog title="Create a robot" onClose={onClose}>
      <form onSubmit={submit} noValidate>
        <Stack gap="sm">
          <Text size="sm">For a pipeline or an agent of a team. A robot does not sign in: it works with tokens that people create for it. It stays when a person leaves, but a token ends when the access of the person who created it is ended.</Text>
          <Select label="Team" placeholder="Choose" data={teams} value={team} onChange={setTeam} allowDeselect={false} searchable required />
          <TextInput label="Name" description="Unique in the team." placeholder="ci" value={name} onChange={(e) => (setName(e.currentTarget.value), create.reset())} error={name && nameProblem} autoComplete="off" autoCapitalize="none" spellCheck={false} required />
          <TextInput label="Description" description="Optional" value={description} onChange={(e) => setDescription(e.currentTarget.value)} error={descriptionProblem} autoComplete="off" />
          {create.isError && (
            <Alert color="red" title="The robot was not created" role="alert">
              {errorMessage(create.error)}
            </Alert>
          )}
          <Group justify="flex-end" gap="xs">
            <Button variant="default" onClick={onClose}>
              Cancel
            </Button>
            <Button type="submit" disabled={!team || !!nameProblem || !!descriptionProblem} loading={create.isPending}>
              Create
            </Button>
          </Group>
        </Stack>
      </form>
    </Dialog>
  );
}

function DeleteRobotDialog({ robot, onClose }: { robot: Robot; onClose: () => void }) {
  const remove = useDeleteRobot();
  const active = robot.tokens.filter((t) => t.status === 'active').length;
  const count = robot.clusters.length;
  return (
    <Dialog title="Delete the robot" onClose={onClose}>
      <Stack gap="sm">
        <Text size="sm" className="fc-break">
          This deletes the robot <b>{robot.name}</b> of the team {robot.team}. {active === 0 ? 'It has no active token.' : `${active === 1 ? 'Its token stops' : `Its ${String(active)} tokens stop`} working at once.`}
        </Text>
        {count > 0 && (
          <Alert color="yellow" title={count === 1 ? 'Its cluster stays' : `Its ${String(count)} clusters stay`}>
            <Stack gap={6}>
              <Text size="sm" className="fc-break">
                {robot.clusters.join(', ')}
              </Text>
              <Text size="sm">Everybody who may connect in the team can still use and delete them. To give them another owner, open a cluster and choose Change owner. A new robot with the same name would own them again.</Text>
            </Stack>
          </Alert>
        )}
        {remove.isError && (
          <Alert color="red" title="Not deleted" role="alert">
            {errorMessage(remove.error)}
          </Alert>
        )}
        <Group justify="flex-end" gap="xs">
          <Button variant="default" onClick={onClose}>
            Cancel
          </Button>
          <Button
            color="red"
            loading={remove.isPending}
            onClick={() =>
              remove.mutate(robot, {
                onSuccess: () => {
                  notifications.show({ color: 'green', message: 'Robot deleted' });
                  onClose();
                },
              })
            }
          >
            Delete robot
          </Button>
        </Group>
      </Stack>
    </Dialog>
  );
}

function RobotCard({ robot, onToken, onRevoke, onDelete }: { robot: Robot; onToken: () => void; onRevoke: (t: Token) => void; onDelete: () => void }) {
  const tokens = robot.tokens.filter((t) => t.status !== 'revoked');
  return (
    <Card withBorder padding="md" component="li" data-testid="robot">
      <Stack gap="sm">
        <Group justify="space-between" align="flex-start" gap="sm">
          <div className="fc-header-text fc-break">
            <Title order={2} fz={18}>
              {robot.name}
            </Title>
            <Text size="sm" c="dimmed">
              Team {robot.team}
              {robot.description && ` · ${robot.description}`}
            </Text>
          </div>
          <Group gap="xs">
            <Button variant="default" onClick={onToken} disabled={!robot.known} aria-label={`Create token for ${robot.name}`}>
              Create token
            </Button>
            <Button variant="light" color="red" onClick={onDelete} aria-label={`Delete ${robot.name}`}>
              Delete
            </Button>
          </Group>
        </Group>
        {!robot.known && <Alert color="yellow">No access rule names this team, so the tokens of the robot do not work.</Alert>}
        <div className="fc-break">
          <Text size="xs" c="dimmed">
            Clusters
          </Text>
          {robot.clusters.length === 0 ? (
            <Text size="sm">none</Text>
          ) : (
            <Group gap="md">
              {robot.clusters.map((c) => (
                <Anchor key={c} component={Link} to={`/clusters/${encodeURIComponent(c)}`} size="sm" className="fc-touch-link">
                  {c}
                </Anchor>
              ))}
            </Group>
          )}
        </div>
        <Stack gap={4}>
          <Text size="xs" c="dimmed">
            Tokens
          </Text>
          {tokens.length === 0 && <Text size="sm">none</Text>}
          {tokens.map((t) => (
            <Group key={t.id} justify="space-between" gap="xs" wrap="nowrap" data-testid="robot-token">
              <div className="fc-break">
                <Text size="sm" fw={700} component="span">
                  {t.name}
                </Text>{' '}
                {t.status === 'expired' && (
                  <Badge variant="default" tt="none">
                    expired
                  </Badge>
                )}
                <Text size="xs" c="dimmed">
                  {t.permissions.join(', ')} · expires {formatDateTime(t.expiresAt)} · {t.lastUsedAt ? `used ${formatRelative(t.lastUsedAt)}` : 'never used'} · created by {t.createdBy}
                </Text>
              </div>
              {t.status === 'active' && (
                <Button variant="light" color="red" onClick={() => onRevoke(t)} aria-label={`Revoke ${t.name} of ${robot.name}`} style={{ flexShrink: 0 }}>
                  Revoke
                </Button>
              )}
            </Group>
          ))}
        </Stack>
      </Stack>
    </Card>
  );
}

export default function RobotsPage() {
  const allowed = managesRobots(useMe().me);
  const info = useInfo();
  const queryClient = useQueryClient();
  const robots = useRobots(allowed);
  const [creating, setCreating] = useState(false);
  const [deleting, setDeleting] = useState<Robot | null>(null);
  const [revoking, setRevoking] = useState<Token | null>(null);
  const [tokenFor, setTokenFor] = useState<Robot | null>(null);
  const closeToken = useCallback(() => setTokenFor(null), []);
  const permissions = robots.data?.permissions ?? [];
  const teams = robots.data?.teams ?? [];
  const items = robots.data?.items ?? [];
  const create = teams.length > 0 && (
    <Button leftSection={<IconPlus size={16} />} onClick={() => setCreating(true)}>
      Create robot
    </Button>
  );
  return (
    <>
      <PageHeader title="Robots" subtitle="Pipelines and agents that work for a team. A robot reaches only the clusters that it owns, never those of people or of the team." actions={create} />
      {!allowed ? (
        <EmptyState title="Not available" description="Robots are managed by the lead of a team." />
      ) : (
        <QueryState query={robots}>
          {() =>
            items.length === 0 ? (
              <EmptyState icon={<IconRobot size={26} />} title="No robots" description="Create one for a pipeline, so that its clusters do not depend on the account of a person." />
            ) : (
              <Stack gap="sm" component="ul" className="fc-cards" aria-label="Robots">
                {items.map((r) => (
                  <RobotCard key={`${r.team}/${r.name}`} robot={r} onToken={() => setTokenFor(r)} onRevoke={setRevoking} onDelete={() => setDeleting(r)} />
                ))}
              </Stack>
            )
          }
        </QueryState>
      )}
      {creating && <CreateRobotDialog teams={teams} onClose={() => setCreating(false)} />}
      {deleting && <DeleteRobotDialog robot={deleting} onClose={() => setDeleting(null)} />}
      {revoking && <RevokeTokenDialog token={revoking} onClose={() => setRevoking(null)} />}
      {tokenFor && info.data && (
        <CreateTokenDialog
          title={`Create a token for ${tokenFor.name}`}
          path={robotTokensPath(tokenFor)}
          settings={info.data.tokens}
          choices={permissions.filter((p) => tokenFor.grantable.includes(p.name))}
          withheld={permissions.map((p) => p.name).filter((name) => !tokenFor.grantable.includes(name))}
          note={`The token acts for the robot in the team ${tokenFor.team}, and only on clusters that the robot owns. What it creates counts against the team.`}
          onCreated={() => void queryClient.invalidateQueries({ queryKey: qk.robots })}
          onClose={closeToken}
        />
      )}
    </>
  );
}
