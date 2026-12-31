import { EmptyState, useMe } from '@franshub/ui-shell';
import { Alert, Button, Group, Stack, Text, TextInput } from '@mantine/core';
import { IconTag } from '@tabler/icons-react';
import { useState } from 'react';
import { errorMessage } from '../api/client';
import { useFreeName, useReservedNames } from '../api/hooks';
import type { ReservedName } from '../api/types';
import { Dialog } from '../components/Dialog';
import { PageHeader } from '../components/PageHeader';
import { QueryState } from '../components/QueryState';
import { PagedRecords, type Column } from '../components/Records';
import { managesNames } from '../lib/access';
import { formatDateTime, ownerText } from '../lib/format';

function lastOwner({ owner, ownerKind, team }: ReservedName): string {
  if (!owner || !ownerKind) return 'an account that was released';
  return ownerKind === 'Robot' && team ? `${team}/${owner} (robot)` : ownerText({ owner, ownerKind });
}

function FreeDialog({ entry, onClose }: { entry: ReservedName; onClose: () => void }) {
  const free = useFreeName();
  return (
    <Dialog title="Free the name" onClose={onClose}>
      <Stack gap="sm">
        <Text size="sm" className="fc-break">
          Everybody can create a cluster with the name <b>{entry.name}</b> at once.
        </Text>
        <Alert color="yellow">Bookmarks and cookies of the old applications can then reach those of the next cluster. Ask the last owner first: {lastOwner(entry)}.</Alert>
        {free.isError && (
          <Alert color="red" title="Not free" role="alert">
            {errorMessage(free.error)}
          </Alert>
        )}
        <Group justify="flex-end" gap="xs">
          <Button variant="default" onClick={onClose}>
            Cancel
          </Button>
          <Button color="red" loading={free.isPending} onClick={() => free.mutate(entry.name, { onSuccess: onClose })}>
            Free name
          </Button>
        </Group>
      </Stack>
    </Dialog>
  );
}

export default function NamesPage() {
  const allowed = managesNames(useMe().me);
  const names = useReservedNames(allowed);
  const [text, setText] = useState('');
  const [freeing, setFreeing] = useState<ReservedName | null>(null);
  const wanted = text.trim().toLowerCase();
  const rows = (names.data?.items ?? []).filter((n) => n.name.includes(wanted) || lastOwner(n).toLowerCase().includes(wanted));
  const columns: Column<ReservedName>[] = [
    {
      label: 'Name',
      plain: true,
      render: (n) => (
        <Text fw={700} size="sm" className="fc-break">
          {n.name}
        </Text>
      ),
    },
    { label: 'Last owner', render: (n) => <span className="fc-break">{lastOwner(n)}</span> },
    { label: 'Free from', render: (n) => formatDateTime(n.freeAt) },
    {
      label: 'Action',
      plain: true,
      render: (n) => (
        <Button variant="default" onClick={() => setFreeing(n)} aria-label={`Free ${n.name}`}>
          Free
        </Button>
      ),
    },
  ];
  return (
    <>
      <PageHeader title="Reserved names" subtitle="The name of a deleted cluster stays with its last owner for seven days, because it is part of the addresses of applications." />
      {!allowed ? (
        <EmptyState title="Not available" description="Only an administrator can open this page." />
      ) : (
        <QueryState query={names}>
          {() => (
            <Stack gap="sm">
              <TextInput label="Search by name or owner" value={text} onChange={(e) => setText(e.currentTarget.value)} autoComplete="off" autoCapitalize="none" spellCheck={false} maw={320} />
              {rows.length ? (
                <PagedRecords key={wanted} label="Reserved names" testId="name-row" columns={columns} rows={rows} rowKey={(n) => n.name} />
              ) : (
                <EmptyState icon={<IconTag size={26} />} title={wanted ? 'No name matches' : 'No name is reserved'} />
              )}
            </Stack>
          )}
        </QueryState>
      )}
      {freeing && <FreeDialog entry={freeing} onClose={() => setFreeing(null)} />}
    </>
  );
}
