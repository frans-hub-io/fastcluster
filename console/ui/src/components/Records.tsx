import { Button, Card, Group, Stack, Table, Text } from '@mantine/core';
import { useMediaQuery } from '@mantine/hooks';
import { useState, type ReactNode } from 'react';

export interface Column<T> {
  label: string;
  render: (row: T) => ReactNode;
  /** Leave out the label on the card, for the title and the actions. */
  plain?: boolean;
}

interface RecordsProps<T> {
  label: string;
  columns: Column<T>[];
  rows: readonly T[];
  rowKey: (row: T, index: number) => string | number;
  testId: string;
  /** The content of a card, instead of every column with its label. */
  card?: (row: T) => ReactNode;
}

const PAGE = 25;

/** Records in pages. Give it a `key` of the filters, so that a new filter starts on the first page. */
export function PagedRecords<T>({ rows, ...rest }: RecordsProps<T>) {
  const [wanted, setPage] = useState(0);
  const page = Math.min(wanted, Math.max(0, Math.ceil(rows.length / PAGE) - 1));
  const from = page * PAGE;
  const shown = rows.slice(from, from + PAGE);
  return (
    <Stack gap="sm">
      <Records {...rest} rows={shown} />
      {rows.length > PAGE && (
        <Group component="nav" justify="space-between" gap="xs" aria-label={`Pages of ${rest.label.toLowerCase()}`}>
          <Button variant="default" disabled={page === 0} onClick={() => setPage(page - 1)}>
            Previous
          </Button>
          <Text size="sm" c="dimmed" aria-live="polite" data-testid="page-range">
            {from + 1}–{from + shown.length} of {rows.length}
          </Text>
          <Button variant="default" disabled={from + PAGE >= rows.length} onClick={() => setPage(page + 1)}>
            Next
          </Button>
        </Group>
      )}
    </Stack>
  );
}

/** A table on wide screens, one card per row on narrow ones. */
export function Records<T>({ label, columns, rows, rowKey, testId, card }: RecordsProps<T>) {
  const narrow = useMediaQuery('(max-width: 62em)', undefined, { getInitialValueInEffect: false });
  if (narrow) {
    return (
      <Stack gap="xs" component="ul" className="fc-cards" aria-label={label}>
        {rows.map((row, i) => (
          <Card key={rowKey(row, i)} withBorder component="li" padding={card ? 'xs' : 'sm'} data-testid={testId}>
            {card ? (
              card(row)
            ) : (
              <Stack gap={8}>
                {columns.map((c) => {
                  const value = c.render(row);
                  if (value === null || value === false) return null;
                  return (
                    <div key={c.label} className="fc-break">
                      {!c.plain && (
                        <Text size="xs" c="dimmed">
                          {c.label}
                        </Text>
                      )}
                      <Text size="sm" component="div">
                        {value}
                      </Text>
                    </div>
                  );
                })}
              </Stack>
            )}
          </Card>
        ))}
      </Stack>
    );
  }
  return (
    <Card withBorder padding={0}>
      <div className="fc-table-wrap" tabIndex={0} role="region" aria-label={label}>
        <Table verticalSpacing="sm" horizontalSpacing="sm" fz="sm">
          <Table.Thead>
            <Table.Tr>
              {columns.map((c) => (
                <Table.Th key={c.label}>{c.plain && c.label === 'Actions' ? <span className="fc-sr">{c.label}</span> : c.label}</Table.Th>
              ))}
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {rows.map((row, i) => (
              <Table.Tr key={rowKey(row, i)} data-testid={testId}>
                {columns.map((c) => (
                  <Table.Td key={c.label} className="fc-cell">
                    {c.render(row)}
                  </Table.Td>
                ))}
              </Table.Tr>
            ))}
          </Table.Tbody>
        </Table>
      </div>
    </Card>
  );
}
