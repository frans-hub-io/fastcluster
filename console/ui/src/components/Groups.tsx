import { Badge, Button, Group, Stack, Text } from '@mantine/core';
import { useState } from 'react';

const SHOWN = 12;

/** Group names as they came. They are text of the identity provider. */
export function Groups({ groups, count = groups.length }: { groups: readonly string[]; count?: number }) {
  const [all, setAll] = useState(false);
  if (count === 0) return <Text size="sm">None. The identity provider sent no groups.</Text>;
  const rows = all ? groups : groups.slice(0, SHOWN);
  const cut = count - groups.length;
  return (
    <Stack gap={6} align="flex-start">
      <Group gap={6} component="ul" className="fc-cards" aria-label="Groups">
        {rows.map((g) => (
          <li key={g} className="fc-break">
            <Badge variant="default" tt="none" className="fc-group" component="span">
              {g}
            </Badge>
          </li>
        ))}
      </Group>
      {groups.length > SHOWN && (
        <Button variant="subtle" onClick={() => setAll(!all)} aria-expanded={all}>
          {all ? 'Show fewer' : `Show all ${String(groups.length)}`}
        </Button>
      )}
      {cut > 0 && (
        <Text size="xs" c="dimmed">
          And {cut} more that are not shown.
        </Text>
      )}
    </Stack>
  );
}
