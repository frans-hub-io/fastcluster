import { EmptyState, useMe } from '@franshub/ui-shell';
import { Anchor, Stack, Text, TextInput } from '@mantine/core';
import { IconUsers } from '@tabler/icons-react';
import { useState } from 'react';
import { Link } from 'react-router';
import { usePeople } from '../api/hooks';
import type { Person } from '../api/types';
import { PageHeader } from '../components/PageHeader';
import { QueryState } from '../components/QueryState';
import { PagedRecords, type Column } from '../components/Records';
import { managesPeople } from '../lib/access';

const COLUMNS: Column<Person>[] = [
  {
    label: 'Person',
    plain: true,
    render: (p) => (
      <Anchor component={Link} to={`/people/${encodeURIComponent(p.name)}`} fw={700} className="fc-touch-link fc-break">
        {p.name}
      </Anchor>
    ),
  },
  { label: 'Browser sessions', render: (p) => p.sessions },
  { label: 'Active tokens', render: (p) => p.tokens },
  { label: 'Clusters', render: (p) => p.clusters },
];

export default function PeoplePage() {
  const allowed = managesPeople(useMe().me);
  const people = usePeople(allowed);
  const [text, setText] = useState('');
  const wanted = text.trim().toLowerCase();
  const rows = (people.data?.items ?? []).filter((p) => p.name.toLowerCase().includes(wanted));
  return (
    <>
      <PageHeader title="People" subtitle="Everybody with an account, an active token or a cluster. Open a person to end their access and hand over their clusters." />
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
