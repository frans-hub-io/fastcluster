import { ErrorState, useCan } from '@franshub/ui-shell';
import { Alert, Button, Card, Group, Radio, Select, SimpleGrid, Stack, Text, TextInput } from '@mantine/core';
import { useState, type SyntheticEvent } from 'react';
import { Link, useNavigate } from 'react-router';
import { errorMessage } from '../api/client';
import { useConsoleMe, useCreateCluster, useProfiles } from '../api/hooks';
import type { Profile, ProfileList } from '../api/types';
import { PageHeader } from '../components/PageHeader';
import { QueryState } from '../components/QueryState';
import { blockers } from '../lib/budget';
import { clusterNameError } from '../lib/names';
import { ttlError } from '../lib/ttl';

function Remaining({ list }: { list: ProfileList }) {
  const rows = [
    ['Clusters', list.remaining.clusters, list.used.clusters, list.limits.clusters],
    ['CPU', list.remaining.cpu, list.used.cpu, list.limits.cpu],
    ['Memory', list.remaining.memory, list.used.memory, list.limits.memory],
    ['Storage', list.remaining.storage, list.used.storage, list.limits.storage],
  ] as const;
  return (
    <Card withBorder padding="md" data-testid="remaining">
      <Text fw={700} component="h2" mb="xs">
        Your remaining budget
      </Text>
      <SimpleGrid cols={{ base: 2, sm: 4 }} spacing="sm">
        {rows.map(([label, left, used, limit]) => (
          <div key={label} className="fc-break">
            <Text size="xs" c="dimmed">
              {label}
            </Text>
            <Text fw={700} size="lg">
              {left} left
            </Text>
            <Text size="xs" c="dimmed">
              {used} of {limit} used
            </Text>
          </div>
        ))}
      </SimpleGrid>
    </Card>
  );
}

function summary(p: Profile): string {
  const b = p.budget;
  return `${b.cpu} CPU · ${b.memory} memory · ${b.storage} storage · ${String(b.pods)} pods · up to ${p.maxTtl}`;
}

function Form({ list }: { list: ProfileList }) {
  const navigate = useNavigate();
  const create = useCreateCluster();
  const firstFit = list.items.find((p) => blockers(p, list).length === 0);
  const [chosen, setChosen] = useState<string | null>(null);
  const profile = list.items.find((p) => p.name === chosen) ?? firstFit;
  const [name, setName] = useState('');
  const [version, setVersion] = useState<string | null>(null);
  const [ttl, setTtl] = useState<string | null>(null);
  const ttlValue = ttl ?? profile?.defaultTtl ?? '';
  const versionValue = version && profile?.versions.includes(version) ? version : (profile?.versions[0] ?? null);
  const nameProblem = clusterNameError(name);
  const ttlProblem = profile ? ttlError(ttlValue, profile.maxTtl) : null;
  const blocked = profile ? blockers(profile, list) : [];
  const ready = !!profile && blocked.length === 0 && !nameProblem && !ttlProblem;

  const submit = (e: SyntheticEvent) => {
    e.preventDefault();
    if (!ready || create.isPending) return;
    create.mutate(
      { name, profile: profile.name, ttl: ttlValue, ...(versionValue ? { kubernetesVersion: versionValue } : {}) },
      { onSuccess: (c) => void navigate(`/clusters/${encodeURIComponent(c.name)}`) },
    );
  };

  return (
    <Stack gap="md" maw={760}>
      <Remaining list={list} />
      {!firstFit && (
        <Alert color="yellow" title="No profile fits your remaining budget">
          Delete a cluster to free budget, or ask an administrator.
        </Alert>
      )}
      <form onSubmit={submit} noValidate>
        <Stack gap="md">
          <Radio.Group label="Profile" value={profile?.name ?? ''} onChange={(v) => (setChosen(v), setTtl(null))}>
            <Stack gap="xs" mt={6}>
              {list.items.map((p) => {
                const why = blockers(p, list);
                return (
                  <Radio.Card key={p.name} value={p.name} disabled={why.length > 0} p="sm" data-testid={`profile-${p.name}`}>
                    <Group wrap="nowrap" align="flex-start" gap="sm">
                      <Radio.Indicator disabled={why.length > 0} />
                      <div className="fc-break">
                        <Text fw={700}>{p.name}</Text>
                        <Text size="sm">{p.description}</Text>
                        <Text size="xs" c="dimmed">
                          {summary(p)}
                        </Text>
                        <Text size="xs" c="dimmed">
                          Pod security: {p.podSecurity} · {p.storageClasses.length ? `storage classes: ${p.storageClasses.map((c) => c.name).join(', ')}` : 'no volumes'}
                        </Text>
                        {why.map((w) => (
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
            description="Lowercase letters, digits and dashes. Unique for the whole installation."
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
          <TextInput
            label="Time to live"
            description={profile ? `Hours or days, such as 8h or 7d. At most ${profile.maxTtl}. The cluster is deleted when it ends${profile.volumes === 'Delete' ? ', with its volumes and all data' : '; its volumes are kept'}.` : 'Choose a profile first.'}
            value={ttlValue}
            onChange={(e) => setTtl(e.currentTarget.value.trim())}
            error={ttlProblem}
            autoComplete="off"
            autoCapitalize="none"
            spellCheck={false}
            required
          />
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

export default function NewClusterPage() {
  const allowed = useCan('clusters:create');
  const me = useConsoleMe();
  const profiles = useProfiles(allowed);
  let body;
  if (!allowed) body = <ErrorState title="You cannot create clusters" message="Your role does not include clusters:create. Ask an administrator." />;
  else if (me.data && !me.data.ownerSupported) body = <ErrorState title="You cannot own a cluster" message="Your user name has characters that a cluster owner cannot have. Ask an administrator." />;
  else body = <QueryState query={profiles}>{() => (profiles.data ? <Form list={profiles.data} /> : null)}</QueryState>;
  return (
    <>
      <PageHeader back={{ label: 'Clusters', to: '/' }} title="New cluster" />
      {body}
    </>
  );
}
