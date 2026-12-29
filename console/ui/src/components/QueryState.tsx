import { EmptyState, ErrorState } from '@franshub/ui-shell';
import { Center, Loader, Stack, Text } from '@mantine/core';
import type { ReactNode } from 'react';
import { ApiError, errorMessage } from '../api/client';

export function Loading({ label = 'Loading…' }: { label?: string }) {
  return (
    <Center py={48} role="status">
      <Stack align="center" gap="xs">
        <Loader size="sm" />
        <Text size="sm" c="dimmed">
          {label}
        </Text>
      </Stack>
    </Center>
  );
}

interface QueryLike {
  data: unknown;
  isPending: boolean;
  isError: boolean;
  error: unknown;
  refetch: () => unknown;
}

/** Loading and error states of a read. A failed refresh keeps the last data and says so. */
export function QueryState({ query, children }: { query: QueryLike; children: () => ReactNode }) {
  if (query.isPending) return <Loading />;
  const denied = query.error instanceof ApiError && (query.error.status === 403 || query.error.status === 404);
  if (query.isError && (query.data === undefined || denied)) {
    if (query.error instanceof ApiError && query.error.status === 404) return <EmptyState title="Not found" description={query.error.message} />;
    if (query.error instanceof ApiError && query.error.status === 403) return <ErrorState title="Access denied" message={errorMessage(query.error)} />;
    return <ErrorState message={errorMessage(query.error)} onRetry={() => void query.refetch()} />;
  }
  return (
    <>
      {query.isError && (
        <div className="fc-stale">
          <ErrorState title="Could not refresh. Showing older data." message={errorMessage(query.error)} onRetry={() => void query.refetch()} />
        </div>
      )}
      {children()}
    </>
  );
}
