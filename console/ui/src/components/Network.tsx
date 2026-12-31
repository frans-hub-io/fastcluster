import { List, Stack, Text } from '@mantine/core';
import type { Profile } from '../api/types';
import { addressText, networkText, rangeText } from '../lib/network';

/** What the Pods of a cluster reach, and whether its applications can have an address. */
export function Network({ egress, routing }: Pick<Profile, 'egress' | 'routing'>) {
  return (
    <Stack gap={4} data-testid="network" className="fc-break">
      <Text size="sm">{networkText({ egress })}</Text>
      {egress.allow.length > 0 && (
        <List size="sm" aria-label="Open address ranges">
          {egress.allow.map((r, i) => (
            <List.Item key={i}>{rangeText(r)}</List.Item>
          ))}
        </List>
      )}
      <Text size="sm">
        {addressText({ routing })} {routing.gateway === 'Shared' ? 'An HTTPRoute gives them one, with the name of the cluster in it.' : 'You reach them with kubectl port-forward.'}
      </Text>
    </Stack>
  );
}
