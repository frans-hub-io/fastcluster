import { Alert, Button, Card, Group, Stack, Text, Title } from '@mantine/core';
import { errorMessage } from '../api/client';
import { useBlockedSignIns, useUnlock } from '../api/hooks';
import type { SignInBlock } from '../api/types';
import { formatDateTime, formatRelative } from '../lib/format';

const STEPS: Record<number, string> = { 1: 'Step 1 of 3, for 5 minutes', 2: 'Step 2 of 3, for 30 minutes', 3: 'Step 3 of 3, until somebody unlocks it' };

/** What failed attempts have blocked, and the way out. Without blocks it shows nothing. */
function Blocks({ name, blocks }: { name: string; blocks: SignInBlock[] }) {
  const unlock = useUnlock();
  return (
    <Stack gap="xs" align="flex-start">
      {blocks.map((b) => (
        <Text size="sm" key={`${String(b.knownBrowser)} ${b.since}`} className="fc-break">
          {b.knownBrowser ? 'A browser that the person has used before' : 'All browsers that the person has not used before'}: {STEPS[b.step] ?? `Step ${String(b.step)}`}. Since{' '}
          <span title={formatDateTime(b.since)}>{formatRelative(b.since)}</span>, last attempt from {b.clientAddress}.
        </Text>
      ))}
      {unlock.isError && (
        <Alert color="red" title="Not unlocked" role="alert">
          {errorMessage(unlock.error)}
        </Alert>
      )}
      <Button variant="default" loading={unlock.isPending} onClick={() => unlock.mutate(name)} aria-label={`Unlock ${name}`}>
        Unlock
      </Button>
    </Stack>
  );
}

export function BlockedSignIn({ name, blocks }: { name: string; blocks: SignInBlock[] }) {
  if (blocks.length === 0) return null;
  return (
    <Alert color="orange" title="Sign-in blocked" data-testid="sign-in-blocked">
      <Stack gap="xs">
        <Text size="sm">Too many attempts with a wrong password. Open sessions and tokens go on. Ask the person whether the attempts were theirs.</Text>
        <Blocks name={name} blocks={blocks} />
      </Stack>
    </Alert>
  );
}

/** For a lead: the people of the team who cannot sign in. */
export function BlockedInTeam({ team }: { team: string }) {
  const people = useBlockedSignIns(team);
  const items = people.data?.items ?? [];
  if (items.length === 0) return null;
  return (
    <Stack gap="xs" component="section">
      <Title order={2} fz={18}>
        Sign-in blocked
      </Title>
      <Text size="sm">Too many attempts with a wrong password. Ask the person whether the attempts were theirs, and tell an administrator if not.</Text>
      {items.map((p) => (
        <Card withBorder padding="md" key={p.name} data-testid="blocked-person">
          <Group gap="xs" mb="xs">
            <Text fw={700} className="fc-break">
              {p.name}
            </Text>
          </Group>
          <Blocks name={p.name} blocks={p.blocked} />
        </Card>
      ))}
    </Stack>
  );
}
