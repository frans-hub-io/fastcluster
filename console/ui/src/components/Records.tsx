import { Card, Stack, Table, Text } from '@mantine/core';
import { useMediaQuery } from '@mantine/hooks';
import type { ReactNode } from 'react';

export interface Column<T> {
  label: string;
  render: (row: T) => ReactNode;
  /** Leave out the label on the card, for the title and the actions. */
  plain?: boolean;
}

/** A table on wide screens, one card per row on narrow ones. */
export function Records<T>({ label, columns, rows, rowKey, testId }: { label: string; columns: Column<T>[]; rows: readonly T[]; rowKey: (row: T, index: number) => string | number; testId: string }) {
  const narrow = useMediaQuery('(max-width: 62em)', undefined, { getInitialValueInEffect: false });
  if (narrow) {
    return (
      <Stack gap="xs" component="ul" className="fc-cards" aria-label={label}>
        {rows.map((row, i) => (
          <Card key={rowKey(row, i)} withBorder component="li" padding="sm" data-testid={testId}>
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
