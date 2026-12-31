import { Anchor, Card, Group, SimpleGrid, Stack, Text, Title } from '@mantine/core';
import { Link } from 'react-router';
import { useProfiles, useTeams } from '../api/hooks';
import type { Quota, Totals } from '../api/types';
import { parseMilli, percent, readable } from '../lib/quantity';
import { ShareBadge } from './Quota';

const ROWS = [
  ['clusters', 'Clusters'],
  ['cpu', 'CPU'],
  ['memory', 'Memory'],
  ['storage', 'Storage'],
] as const;

function Left({ limit, granted, remaining }: { limit: Totals; granted: Totals; remaining: Totals }) {
  return (
    <SimpleGrid cols={{ base: 2, sm: 4 }} spacing="md">
      {ROWS.map(([key, label]) => (
        <div key={key} className="fc-break">
          <Text size="xs" c="dimmed">
            {label}
          </Text>
          <Text fw={700}>
            {readable(String(remaining[key]))} <span className="fc-dimmed fc-of">of {readable(String(limit[key]))} left</span>
          </Text>
          <div className="fc-meter" aria-hidden="true">
            <div className="fc-meter-granted" style={{ width: `${String(percent(String(granted[key]), limit[key]) ?? 0)}%` }} />
          </div>
        </div>
      ))}
    </SimpleGrid>
  );
}

function line({ remaining: r }: Quota): string {
  const gone = ROWS.filter(([key]) => (parseMilli(String(r[key])) ?? 0n) <= 0n).map(([key, label]) => (key === 'cpu' ? label : label.toLowerCase()));
  if (gone.length > 0) return `No room for another cluster: no ${gone.join(', ')} left.`;
  return `${String(r.clusters)} ${r.clusters === 1 ? 'cluster' : 'clusters'}, ${readable(r.cpu)} CPU, ${readable(r.memory)} memory and ${readable(r.storage)} storage left`;
}

/** What one more cluster can still take, for the person and for each team where they create clusters. */
export function QuotaLeft() {
  const own = useProfiles();
  const teams = useTeams().data?.items.filter((t) => t.create && t.known) ?? [];
  if (!own.data) return null;
  const { limits, used, remaining, requireTeam } = own.data;
  return (
    <Card withBorder padding="md" component="section" aria-label="Budget left" data-testid="quota-left">
      <Stack gap="sm">
        <Group justify="space-between" gap="xs">
          <Title order={2} fz={16}>
            Room for your clusters
          </Title>
          <Anchor component={Link} to="/usage" size="sm" className="fc-touch-link">
            Compare usage
          </Anchor>
        </Group>
        <Left limit={limits} granted={used} remaining={remaining} />
        {teams.length > 0 && (
          <ul className="fc-cards">
            {teams.map((t) => (
              <Group key={t.name} component="li" gap="xs" justify="space-between">
                <Text size="sm" className="fc-break" component="div">
                  <Anchor component={Link} to={`/usage?scope=${encodeURIComponent(`team:${t.name}`)}`} className="fc-touch-link" size="sm" fw={700}>
                    Team {t.name}
                  </Anchor>{' '}
                  <span className="fc-dimmed">{line(t.quota)}</span>
                </Text>
                {t.quota.share >= 80 && <ShareBadge share={t.quota.share} of={t.quota.shareOf} />}
              </Group>
            ))}
          </ul>
        )}
        {requireTeam && (
          <Text size="xs" c="dimmed">
            Every cluster needs a team here, and counts against both limits.
          </Text>
        )}
      </Stack>
    </Card>
  );
}
