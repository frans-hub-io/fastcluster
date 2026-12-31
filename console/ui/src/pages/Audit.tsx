import { EmptyState, ErrorState, useCan } from '@franshub/ui-shell';
import { Autocomplete, Button, Card, Code, Group, SimpleGrid, Stack, Text, TextInput } from '@mantine/core';
import { useState, type SyntheticEvent } from 'react';
import { useAudit, type AuditFilters } from '../api/hooks';
import type { AuditRecord } from '../api/types';
import { PageHeader } from '../components/PageHeader';
import { QueryState } from '../components/QueryState';
import { Records, type Column } from '../components/Records';
import { formatDateTime, toInstant } from '../lib/format';

const ACTIONS = ['auth.*', 'auth.login', 'auth.account', 'auth.denied', 'cluster.*', 'cluster.create', 'cluster.update', 'cluster.delete', 'credential.*', 'credential.issue', 'access.*', 'login.*', 'login.confirm', 'login.refuse', 'token.*', 'token.create', 'token.revoke'];
const NONE: AuditFilters = { action: '', principal: '', cluster: '', since: '', until: '' };

const COLUMNS: Column<AuditRecord>[] = [
  { label: 'Time', render: (r) => formatDateTime(r.at) },
  { label: 'Action', render: (r) => <b>{r.action}</b> },
  { label: 'Who', render: (r) => r.principal },
  { label: 'Roles', render: (r) => r.roles || '—' },
  { label: 'Cluster', render: (r) => r.cluster ?? '—' },
  {
    label: 'Detail',
    render: (r) => (
      <details>
        <summary className="fc-summary">Show detail</summary>
        <Code block className="fc-code">
          {JSON.stringify(r.detail, null, 2)}
        </Code>
      </details>
    ),
  },
];

function Results({ filters }: { filters: AuditFilters }) {
  const audit = useAudit(filters);
  return (
    <QueryState query={audit}>
      {() => {
        const rows = audit.data?.pages.flatMap((p) => p.items) ?? [];
        if (!rows.length) return <EmptyState title="No events" description="Nothing matches these filters." />;
        return (
          <Stack gap="sm">
            <Records label="Audit events" testId="audit-row" columns={COLUMNS} rows={rows} rowKey={(r) => r.id} />
            {audit.hasNextPage && (
              <Group justify="center">
                <Button variant="default" onClick={() => void audit.fetchNextPage()} loading={audit.isFetchingNextPage}>
                  Load older events
                </Button>
              </Group>
            )}
          </Stack>
        );
      }}
    </QueryState>
  );
}

function Search() {
  const [draft, setDraft] = useState(NONE);
  const [filters, setFilters] = useState(NONE);
  const set = (key: keyof AuditFilters) => (value: string) => setDraft((d) => ({ ...d, [key]: value }));
  const apply = (e: SyntheticEvent) => {
    e.preventDefault();
    setFilters({
      action: draft.action.trim(),
      principal: draft.principal.trim(),
      cluster: draft.cluster.trim(),
      since: toInstant(draft.since),
      until: toInstant(draft.until),
    });
  };
  return (
    <Stack gap="md">
      <Card withBorder padding="md">
        <form onSubmit={apply} aria-label="Filters">
          <SimpleGrid cols={{ base: 1, xs: 2, md: 3 }} spacing="sm">
            <Autocomplete label="Action" description="End with * for a prefix" data={ACTIONS} value={draft.action} onChange={set('action')} />
            <TextInput label="Who" description="Exact name" value={draft.principal} onChange={(e) => set('principal')(e.currentTarget.value)} />
            <TextInput label="Cluster" description="Exact name" value={draft.cluster} onChange={(e) => set('cluster')(e.currentTarget.value)} />
            <TextInput label="From" description="Your local time" type="datetime-local" value={draft.since} onChange={(e) => set('since')(e.currentTarget.value)} />
            <TextInput label="Before" description="Your local time" type="datetime-local" value={draft.until} onChange={(e) => set('until')(e.currentTarget.value)} />
          </SimpleGrid>
          <Group gap="xs" mt="sm">
            <Button type="submit">Search</Button>
            <Button variant="default" onClick={() => (setDraft(NONE), setFilters(NONE))}>
              Clear
            </Button>
          </Group>
        </form>
      </Card>
      <Text size="xs" c="dimmed">
        Newest first.
      </Text>
      <Results filters={filters} />
    </Stack>
  );
}

export default function AuditPage() {
  const allowed = useCan('audit:read');
  return (
    <>
      <PageHeader title="Audit" subtitle="Who did what in the console." />
      {allowed ? <Search /> : <ErrorState title="Access denied" message="Your role does not include audit:read." />}
    </>
  );
}
