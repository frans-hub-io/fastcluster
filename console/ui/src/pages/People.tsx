import { EmptyState, useMe } from '@franshub/ui-shell';
import { Anchor, Badge, Button, Group, Stack, Text, TextInput } from '@mantine/core';
import { IconPlus, IconUsers } from '@tabler/icons-react';
import { useState } from 'react';
import { Link } from 'react-router';
import { useInfo, usePeople } from '../api/hooks';
import type { Person } from '../api/types';
import { AddPersonDialog } from '../components/AccountDialogs';
import { PageHeader } from '../components/PageHeader';
import { QueryState } from '../components/QueryState';
import { PagedRecords, type Column } from '../components/Records';
import { managesPeople } from '../lib/access';

/** What keeps a local account from a sign-in, or still has to happen. */
function Status({ person }: { person: Person }) {
  const { local } = person;
  if (!local) return null;
  const badge = (color: string, text: string) => (
    <Badge color={color} variant="light">
      {text}
    </Badge>
  );
  if (local.disabled) return badge('red', 'Disabled');
  if (local.blocked.length) return badge('orange', 'Sign-in blocked');
  if (!local.access) return badge('yellow', 'No role');
  return local.mustChangePassword ? badge('blue', 'One-time password') : null;
}

const COLUMNS: Column<Person>[] = [
  {
    label: 'Person',
    plain: true,
    render: (p) => (
      <Group gap="xs">
        <Anchor component={Link} to={`/people/${encodeURIComponent(p.name)}`} fw={700} className="fc-touch-link fc-break">
          {p.name}
        </Anchor>
        <Status person={p} />
      </Group>
    ),
  },
  { label: 'Browser sessions', render: (p) => p.sessions },
  { label: 'Active tokens', render: (p) => p.tokens },
  { label: 'Clusters', render: (p) => p.clusters },
];

export default function PeoplePage() {
  const allowed = managesPeople(useMe().me);
  const people = usePeople(allowed);
  const local = useInfo().data?.features.local ?? false;
  const [adding, setAdding] = useState(false);
  const [text, setText] = useState('');
  const wanted = text.trim().toLowerCase();
  const rows = (people.data?.items ?? []).filter((p) => p.name.toLowerCase().includes(wanted));
  return (
    <>
      <PageHeader
        title="People"
        subtitle="Everybody with an account, an active token or a cluster. Open a person to end their access and hand over their clusters."
        actions={
          allowed && local ? (
            <Button leftSection={<IconPlus size={16} />} onClick={() => setAdding(true)}>
              Add person
            </Button>
          ) : undefined
        }
      />
      {!allowed ? (
        <EmptyState title="Not available" description="Only an administrator can open this page." />
      ) : (
        <QueryState query={people}>
          {() => (
            <Stack gap="sm">
              <TextInput label="Search by name" value={text} onChange={(e) => setText(e.currentTarget.value)} autoComplete="off" autoCapitalize="none" spellCheck={false} maw={320} />
              {rows.length ? (
                <PagedRecords key={wanted} label="People" testId="person-row" columns={COLUMNS} rows={rows} rowKey={(p) => p.name} card={(p) => <PersonCard person={p} />} />
              ) : (
                <EmptyState icon={<IconUsers size={26} />} title="Nobody matches" />
              )}
            </Stack>
          )}
        </QueryState>
      )}
      {adding && <AddPersonDialog groups={people.data?.groups ?? []} onClose={() => setAdding(false)} />}
    </>
  );
}

function PersonCard({ person }: { person: Person }) {
  return (
    <>
      {COLUMNS[0]?.render(person)}
      <Text size="xs" c="dimmed">
        {`sessions: ${String(person.sessions)} · active tokens: ${String(person.tokens)} · clusters: ${String(person.clusters)}`}
      </Text>
    </>
  );
}
