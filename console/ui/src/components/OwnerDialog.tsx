import { Alert, Button, Group, List, Radio, Select, Stack, Text, TextInput } from '@mantine/core';
import { notifications } from '@mantine/notifications';
import { useState, type SyntheticEvent } from 'react';
import { errorMessage } from '../api/client';
import { useChangeOwner, useRobots } from '../api/hooks';
import type { Cluster, OwnerKind, OwnerRef } from '../api/types';
import { ownerText } from '../lib/format';
import { Dialog } from './Dialog';

function consequences(kind: OwnerKind, cluster: Cluster, robot: string | null, person: string): string[] {
  const team = cluster.team ?? '';
  const personal = cluster.ownerKind === 'User';
  const members = `${kind === 'Robot' ? `The robot ${robot ?? ''} and everybody` : 'Everybody'} who may connect in the team ${team}`;
  if (kind === 'User') {
    return [
      `Only ${person || 'the new owner'} can connect after this. ${cluster.own ? 'You lose' : `${ownerText(cluster)} loses`} access to it.`,
      'A kubeconfig that was downloaded before works until it expires, at most 24 hours.',
      `It counts against the limit of ${person || 'the new owner'}${cluster.team ? ` and still against the team ${team}` : ''}.`,
    ];
  }
  return [
    `${members} ${kind === 'Robot' ? 'get' : 'gets'} full access to the cluster and to all data in it, and can delete it.`,
    personal ? `It counts against the team only, no longer against ${cluster.own ? 'you' : cluster.owner}.` : 'It still counts against the team.',
    ...(cluster.own ? ['You cannot take it back. Only a lead of the team or an administrator can change the owner again.'] : []),
    `It stays in the team ${team} for good. It can never move to another team.`,
  ];
}

/** Gives one cluster, or all clusters of a person who leaves, to another owner. */
export function OwnerDialog({ clusters, onClose }: { clusters: Cluster[]; onClose: () => void }) {
  const change = useChangeOwner();
  const [first] = clusters;
  const one = clusters.length === 1 ? first : undefined;
  const kinds: OwnerKind[] = one ? one.actions.owner : (['Team', 'User'] as const).filter((k) => clusters.some((c) => c.actions.owner.includes(k)));
  const robots = useRobots(kinds.includes('Robot'));
  const names = robots.data?.items.filter((r) => r.team === one?.team && !(one.ownerKind === 'Robot' && one.owner === r.name)).map((r) => r.name) ?? [];
  const [kind, setKind] = useState<OwnerKind | undefined>(kinds[0]);
  const [robot, setRobot] = useState<string | null>(null);
  const [person, setPerson] = useState('');
  const [busy, setBusy] = useState(false);
  const [failed, setFailed] = useState<string[]>([]);
  const concerned = clusters.filter((c) => kind && c.actions.owner.includes(kind));
  const skipped = clusters.length - concerned.length;
  const only = kinds.length === 1 && kind === 'Team' && one;
  const ready = concerned.length > 0 && (kind === 'Team' || (kind === 'Robot' ? !!robot : person.trim() !== ''));

  const submit = async (e: SyntheticEvent) => {
    e.preventDefault();
    if (!ready || busy || !kind) return;
    setBusy(true);
    const problems: string[] = [];
    for (const c of concerned) {
      const owner: OwnerRef = kind === 'Team' ? { kind } : { kind, name: kind === 'Robot' ? robot : person.trim() };
      try {
        await change.mutateAsync({ name: c.name, owner });
      } catch (err) {
        problems.push(one ? errorMessage(err) : `${c.name}: ${errorMessage(err)}`);
      }
    }
    setBusy(false);
    setFailed(problems);
    if (problems.length === 0) {
      notifications.show({ color: 'green', message: one ? `${one.name} has a new owner` : `${String(concerned.length)} clusters have a new owner` });
      onClose();
    }
  };

  const labels: Record<OwnerKind, string> = { Team: one ? `The team ${one.team ?? ''}` : 'The team of each cluster', Robot: 'A robot of the team', User: 'Another person' };
  const changes = one && kind ? consequences(kind, one, robot, person.trim()) : [];
  return (
    <Dialog title={only ? 'Hand over to the team' : one ? 'Change the owner' : 'Hand over all clusters'} onClose={onClose}>
      <form onSubmit={(e) => void submit(e)} noValidate>
        <Stack gap="sm">
          <Text size="sm" className="fc-break">
            {only ? (
              <>
                This gives <b>{only.name}</b> to the team <b>{only.team}</b>.
              </>
            ) : one ? (
              <>
                <b>{one.name}</b> belongs to {one.own ? 'you' : ownerText(one)}.
              </>
            ) : (
              <>
                {clusters.length} clusters of <b>{first?.owner}</b>.
              </>
            )}
          </Text>
          {!only && (
            <Radio.Group label="New owner" value={kind ?? ''} onChange={(v) => (setKind(v as OwnerKind), setFailed([]))}>
              <Stack gap="xs" mt={6}>
                {kinds.map((k) => (
                  <Radio.Card key={k} value={k} p="sm">
                    <Group wrap="nowrap" gap="sm">
                      <Radio.Indicator />
                      <Text size="sm" className="fc-break">
                        {labels[k]}
                      </Text>
                    </Group>
                  </Radio.Card>
                ))}
              </Stack>
            </Radio.Group>
          )}
          {kind === 'Robot' &&
            (robots.data && names.length === 0 ? (
              <Alert color="yellow">The team has no other robot. Create one on the page Robots.</Alert>
            ) : (
              <Select label="Robot" placeholder="Choose" data={names} value={robot} onChange={setRobot} allowDeselect={false} required />
            ))}
          {kind === 'User' && (
            <TextInput
              label="Person"
              description="The user name exactly as the identity provider sends it. The console cannot check that the person exists."
              value={person}
              onChange={(e) => (setPerson(e.currentTarget.value), setFailed([]))}
              autoComplete="off"
              autoCapitalize="none"
              spellCheck={false}
              required
            />
          )}
          {changes.length > 0 && (
            <Alert color="yellow" title="What changes" data-testid="consequences">
              <List size="sm" spacing={6}>
                {changes.map((c) => (
                  <List.Item key={c}>{c}</List.Item>
                ))}
              </List>
            </Alert>
          )}
          {!one && kind === 'Team' && <Text size="sm">Everybody who may connect in the team of a cluster gets full access to it. The clusters stay in their teams for good.</Text>}
          {skipped > 0 && (
            <Alert color="yellow">
              {skipped === 1 ? 'One cluster has no team and stays' : `${String(skipped)} clusters have no team and stay`} with this person. Give {skipped === 1 ? 'it' : 'them'} to another person or delete {skipped === 1 ? 'it' : 'them'}.
            </Alert>
          )}
          {failed.length > 0 && (
            <Alert color="red" title={one ? 'The owner did not change' : 'Some clusters keep their owner'} role="alert">
              {failed.map((f) => (
                <Text key={f} size="sm" className="fc-break">
                  {f}
                </Text>
              ))}
            </Alert>
          )}
          <Group justify="flex-end" gap="xs">
            <Button variant="default" onClick={onClose}>
              Cancel
            </Button>
            <Button type="submit" disabled={!ready} loading={busy}>
              {only ? 'Hand over' : 'Change owner'}
            </Button>
          </Group>
        </Stack>
      </form>
    </Dialog>
  );
}
