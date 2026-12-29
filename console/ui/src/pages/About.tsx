import { Anchor, Card, SimpleGrid, Stack, Text, Title } from '@mantine/core';
import { useConsoleMe, useInfo } from '../api/hooks';
import { PageHeader } from '../components/PageHeader';
import { QueryState } from '../components/QueryState';
import { DOCS_URL } from '../lib/links';

function Facts({ title, rows }: { title: string; rows: [string, string][] }) {
  return (
    <Card withBorder padding="md" component="section">
      <Stack gap="xs">
        <Title order={2} fz={18}>
          {title}
        </Title>
        {rows.map(([label, value]) => (
          <div key={label} className="fc-break">
            <Text size="xs" c="dimmed">
              {label}
            </Text>
            <Text size="sm">{value}</Text>
          </div>
        ))}
      </Stack>
    </Card>
  );
}

export default function AboutPage() {
  const info = useInfo();
  const me = useConsoleMe();
  return (
    <>
      <PageHeader title="About" subtitle="This installation and your access." />
      <QueryState query={info}>
        {() =>
          info.data && (
            <Stack gap="md">
              <SimpleGrid cols={{ base: 1, sm: 2 }} spacing="md">
                <Facts
                  title="Console"
                  rows={[
                    ['Version', info.data.version],
                    ['Kubernetes versions', info.data.kubernetesVersions.join(', ')],
                    ['MCP endpoint', `${window.location.origin}/mcp`],
                    ['Sign-in kubeconfig', info.data.features.kubeconfig.signin ? 'available' : 'not available yet'],
                    ['Temporary kubeconfig', info.data.features.kubeconfig.temporary ? 'available' : 'off'],
                  ]}
                />
                {me.data && (
                  <Facts
                    title="Your access"
                    rows={[
                      ['Name', me.data.name],
                      ['Roles', me.data.roles.join(', ') || 'none'],
                      ['Permissions', me.data.permissions.global.join(', ') || 'none'],
                    ]}
                  />
                )}
              </SimpleGrid>
              <Anchor href={DOCS_URL} target="_blank" rel="noopener noreferrer" className="fc-touch-link">
                FastCluster documentation (opens in a new tab)
              </Anchor>
            </Stack>
          )
        }
      </QueryState>
    </>
  );
}
