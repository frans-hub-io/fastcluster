import { Anchor, Group, Stack, Text, Title } from '@mantine/core';
import { useEffect, type ReactNode } from 'react';
import { Link } from 'react-router';

export function PageHeader({ back, title, subtitle, actions, badges }: { back?: { label: string; to: string }; title: string; subtitle?: ReactNode; actions?: ReactNode; badges?: ReactNode }) {
  useEffect(() => {
    document.title = `${title} · FastCluster`;
  }, [title]);
  return (
    <Stack gap={6} mb="md">
      {back && (
        <Anchor component={Link} to={back.to} size="sm" className="fc-touch-link">
          ← {back.label}
        </Anchor>
      )}
      <Group justify="space-between" align="flex-start" gap="sm" wrap="wrap">
        <Stack gap={4} className="fc-header-text">
          <Group gap="sm" wrap="wrap" align="center">
            <Title order={1} fz={{ base: 22, sm: 26 }} className="fc-break">
              {title}
            </Title>
            {badges}
          </Group>
          {subtitle && (
            <Text size="sm" c="dimmed" component="div">
              {subtitle}
            </Text>
          )}
        </Stack>
        {actions && (
          <Group gap="xs" wrap="wrap">
            {actions}
          </Group>
        )}
      </Group>
    </Stack>
  );
}
