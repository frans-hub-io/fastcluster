import { Anchor, Button, Card, SimpleGrid, Stack, Text, Title } from '@mantine/core';
import { useState, type ReactNode } from 'react';
import { Link } from 'react-router';
import { useConsoleMe, useInfo } from '../api/hooks';
import type { Me } from '../api/types';
import { ChangePasswordDialog } from '../components/ChangePasswordDialog';
import { Groups } from '../components/Groups';
import { PageHeader } from '../components/PageHeader';
import { QueryState } from '../components/QueryState';
import { Records, type Column } from '../components/Records';
import { AskAdministrator } from '../components/Support';
import { useAnywhere } from '../lib/access';
import { DOCS_URL } from '../lib/links';

function Facts({ title, rows, children }: { title: string; rows: [string, ReactNode][]; children?: ReactNode }) {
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
            <Text size="sm" component="div">
              {value}
            </Text>
          </div>
        ))}
        {children}
      </Stack>
    </Card>
  );
}

interface TeamRow {
  name: string;
  roles: string[];
  permissions: string[];
}

const TEAMS: Column<TeamRow>[] = [
  { label: 'Team', plain: true, render: (t) => <b>{t.name}</b> },
  { label: 'Roles', render: (t) => t.roles.join(', ') || '—' },
  { label: 'Permissions there', render: (t) => t.permissions.join(', ') || '—' },
];

function teamsOf(me: Me): TeamRow[] {
  const names = [...new Set([...Object.keys(me.teamRoles), ...Object.keys(me.permissions.scopes)])].sort((a, b) => a.localeCompare(b));
  return names.map((name) => ({ name, roles: me.teamRoles[name] ?? [], permissions: me.permissions.scopes[name] ?? [] }));
}

function Access({ me }: { me: Me }) {
  const teams = teamsOf(me);
  return (
    <>
      <Stack gap="xs" component="section" data-testid="teams">
        <Title order={2} fz={18}>
          Your teams
        </Title>
        {teams.length === 0 ? (
          <Text size="sm">No access rule puts you in a team.</Text>
        ) : (
          <Records label="Your teams" testId="team-row" columns={TEAMS} rows={teams} rowKey={(t) => t.name} />
        )}
      </Stack>
      <Stack gap={4}>
        <AskAdministrator>Something is missing? Send your administrator your name and your groups. The access rules give roles to groups and names.</AskAdministrator>
        <Text size="sm">After a change of your groups, sign out and in again.</Text>
      </Stack>
    </>
  );
}

export default function AboutPage() {
  const info = useInfo();
  const me = useConsoleMe();
  const tokens = useAnywhere('tokens:read');
  const [changing, setChanging] = useState(false);
  return (
    <>
      <PageHeader title="About" subtitle="Your access and this installation." />
      <QueryState query={info}>
        {() =>
          info.data && (
            <Stack gap="lg">
              <SimpleGrid cols={{ base: 1, md: 2 }} spacing="md">
                {me.data && (
                  <Facts
                    title="Your access"
                    rows={[
                      ['Name', me.data.name],
                      [me.data.localAccount ? 'Groups' : 'Groups that the identity provider sent', <Groups key="groups" groups={me.data.groups} />],
                      ['Roles everywhere', me.data.globalRoles.join(', ') || 'none'],
                      ['Permissions everywhere', me.data.permissions.global.join(', ') || 'none'],
                    ]}
                  >
                    {me.data.localAccount && (
                      <div>
                        <Button variant="default" onClick={() => setChanging(true)}>
                          Change password
                        </Button>
                      </div>
                    )}
                  </Facts>
                )}
                <Facts
                  title="Console"
                  rows={[
                    ['Version', info.data.version],
                    ['Kubernetes versions', info.data.kubernetesVersions.join(', ')],
                    ['MCP endpoint', `${window.location.origin}/mcp`],
                  ]}
                >
                  {tokens && (
                    <Anchor component={Link} to="/tokens" size="sm" className="fc-touch-link">
                      Settings for an MCP client
                    </Anchor>
                  )}
                  <Anchor href={DOCS_URL} target="_blank" rel="noopener noreferrer" size="sm" className="fc-touch-link">
                    FastCluster documentation (opens in a new tab)
                  </Anchor>
                </Facts>
              </SimpleGrid>
              {me.data && <Access me={me.data} />}
            </Stack>
          )
        }
      </QueryState>
      {changing && <ChangePasswordDialog onClose={() => setChanging(false)} />}
    </>
  );
}
