import { Badge, Card, Group, SimpleGrid, Stack, Text } from '@mantine/core';
import { IconAlertTriangle, IconCircleX } from '@tabler/icons-react';
import type { ReactNode } from 'react';
import type { LimitedResource, Quota } from '../api/types';
import { severity, shareText } from '../lib/budget';
import { percent, readable } from '../lib/quantity';

/** The highest share of a limit that is granted, with the resource it is about. A share at risk has an icon and a word, not only a colour. */
export function ShareBadge({ share, of }: { share: number; of?: LimitedResource | null }) {
  const level = severity(share);
  if (level === 'ok') return <span>{shareText(share, of)}</span>;
  const critical = level === 'critical';
  return (
    <Badge variant="light" color={critical ? 'red' : 'yellow'} leftSection={critical ? <IconCircleX size={13} /> : <IconAlertTriangle size={13} />}>
      {shareText(share, of)} {critical ? 'full' : 'at risk'}
    </Badge>
  );
}

export function QuotaLegend() {
  return (
    <Group gap="md" aria-hidden="true" className="fc-legend">
      <span className="fc-key fc-key-used">Used, by the limits of Pods</span>
      <span className="fc-key fc-key-granted">Granted to clusters</span>
      <span className="fc-key fc-key-limit">Limit</span>
    </Group>
  );
}

function Meter({ label, granted, used, limit, left }: { label: string; granted: string; used?: string; limit: string; left: string }) {
  return (
    <div className="fc-break" data-testid={`meter-${label.toLowerCase()}`}>
      <Group justify="space-between" gap="xs" wrap="nowrap" align="baseline">
        <Text size="sm">{label}</Text>
        <Text size="sm" fw={700}>
          {readable(left)} left
        </Text>
      </Group>
      <div className="fc-meter" aria-hidden="true">
        <div className="fc-meter-granted" style={{ width: `${String(percent(granted, limit) ?? 0)}%` }} />
        {used !== undefined && <div className="fc-meter-used" style={{ width: `${String(percent(used, limit) ?? 0)}%` }} />}
      </div>
      <Text size="xs" c="dimmed">
        {readable(granted)} of {readable(limit)} granted{used !== undefined && `, ${readable(used)} used`}
      </Text>
    </div>
  );
}

/** Limit, granted and used of one person or team. */
export function QuotaCard({ title, quota, note }: { title: string; quota: Quota; note?: ReactNode }) {
  const { limit, granted, used, remaining } = quota;
  return (
    <Card withBorder padding="md" data-testid="quota">
      <Stack gap="md">
        <Group justify="space-between" gap="xs">
          <Text fw={700} component="h2">
            {title}
          </Text>
          <ShareBadge share={quota.share} of={quota.shareOf} />
        </Group>
        <SimpleGrid cols={{ base: 1, xs: 2, md: 4 }} spacing="lg">
          <Meter label="Clusters" granted={String(granted.clusters)} limit={String(limit.clusters)} left={String(remaining.clusters)} />
          <Meter label="CPU" granted={granted.cpu} used={used.cpu} limit={limit.cpu} left={remaining.cpu} />
          <Meter label="Memory" granted={granted.memory} used={used.memory} limit={limit.memory} left={remaining.memory} />
          <Meter label="Storage" granted={granted.storage} used={used.storage} limit={limit.storage} left={remaining.storage} />
        </SimpleGrid>
        <Group justify="space-between" gap="xs">
          <QuotaLegend />
          <Text size="xs" c="dimmed">
            {quota.origin.kind === 'configuration' ? 'Limit set for this team in the configuration.' : 'Default limit of the installation.'}
          </Text>
        </Group>
        {note}
      </Stack>
    </Card>
  );
}

/** One amount against another in one cell, so that rows compare at a glance. */
export function UsedOf({ used, granted, label }: { used: string; granted: string; label: string }) {
  const share = percent(used, granted);
  return (
    <div className="fc-used-of">
      <Text size="sm" component="div">
        {readable(used)} <span className="fc-dimmed">of {readable(granted)}</span>
      </Text>
      <div className="fc-meter fc-meter-small" role="img" aria-label={`${label}: ${share === null ? 'no share' : `${String(Math.round(share))} %`}`}>
        <div className="fc-meter-used" style={{ width: `${String(share ?? 0)}%` }} />
      </div>
    </div>
  );
}
