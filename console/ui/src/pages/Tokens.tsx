import { EmptyState, useCan } from '@franshub/ui-shell';
import { Alert, Badge, Button, Card, Group, Select, Stack, Text, Title } from '@mantine/core';
import { notifications } from '@mantine/notifications';
import { useQueryClient } from '@tanstack/react-query';
import { IconKey, IconPlus } from '@tabler/icons-react';
import { useCallback, useState } from 'react';
import { API, errorMessage } from '../api/client';
import { qk, useInfo, useRevokeAllTokens, useTokens } from '../api/hooks';
import type { Token } from '../api/types';
import { Dialog } from '../components/Dialog';
import { PageHeader } from '../components/PageHeader';
import { QueryState } from '../components/QueryState';
import { PagedRecords, type Column } from '../components/Records';
import { CreateTokenDialog, McpClientConfig, PipelineHint, RevokeTokenDialog } from '../components/TokenDialogs';
import { useAnywhere } from '../lib/access';
import { formatDateTime, formatRelative } from '../lib/format';
import { mcpUrl, TOKEN_PLACEHOLDER } from '../lib/mcpConfig';

const STATUS_COLOR: Record<Token['status'], string> = { active: 'green', expired: 'gray', revoked: 'red' };

function RevokeAllDialog({ owner, count, onClose }: { owner: string; count: number; onClose: () => void }) {
  const revoke = useRevokeAllTokens();
  return (
    <Dialog title="Revoke all tokens" onClose={onClose}>
      <Stack gap="sm">
        <Text size="sm" className="fc-break">
          {count === 1 ? 'The active token' : `All ${String(count)} active tokens`} of <b>{owner}</b> {count === 1 ? 'stops' : 'stop'} working. This cannot be undone. The person can create new ones while they have access.
        </Text>
        {revoke.isError && (
          <Alert color="red" title="Not all tokens are revoked" role="alert">
            {errorMessage(revoke.error)}
          </Alert>
        )}
        <Group justify="flex-end" gap="xs">
          <Button variant="default" onClick={onClose}>
            Cancel
          </Button>
          <Button
            color="red"
            loading={revoke.isPending}
            onClick={() =>
              revoke.mutate(owner, {
                onSuccess: (r) => {
                  notifications.show({ color: 'green', message: `${String(r.revoked)} ${r.revoked === 1 ? 'token' : 'tokens'} revoked` });
                  onClose();
                },
              })
            }
          >
            Revoke all
          </Button>
        </Group>
      </Stack>
    </Dialog>
  );
}

export default function TokensPage() {
  const canRead = useAnywhere('tokens:read');
  const canWrite = useAnywhere('tokens:write');
  const admin = useCan('tokens:admin');
  const info = useInfo();
  const queryClient = useQueryClient();
  const tokens = useTokens();
  const [creating, setCreating] = useState(false);
  const [revoking, setRevoking] = useState<Token | null>(null);
  const [owner, setOwner] = useState<string | null>(null);
  const [revokingAll, setRevokingAll] = useState(false);
  const all = tokens.data ?? [];
  const owners = [...new Set(all.map((t) => t.owner))].sort((a, b) => a.localeCompare(b));
  const rows = all.filter((t) => !owner || t.owner === owner);
  const active = rows.filter((t) => t.status === 'active').length;
  const closeCreate = useCallback(() => setCreating(false), []);

  const columns: Column<Token>[] = [
    {
      label: 'Name',
      plain: true,
      render: (t) => (
        <>
          <b>{t.name}</b>
          {t.description && (
            <Text size="xs" c="dimmed">
              {t.description}
            </Text>
          )}
        </>
      ),
    },
    ...(admin ? [{ label: 'Owner', render: (t: Token) => t.owner }] : []),
    {
      label: 'Status',
      render: (t) => (
        <Badge variant={t.status === 'expired' ? 'default' : 'light'} color={STATUS_COLOR[t.status]} tt="none" size="lg">
          {t.status}
        </Badge>
      ),
    },
    { label: 'Permissions', render: (t) => t.permissions.join(', ') },
    { label: 'Expires', render: (t) => formatDateTime(t.expiresAt) },
    { label: 'Last used', render: (t) => (t.lastUsedAt ? formatRelative(t.lastUsedAt) : 'never') },
    {
      label: 'Actions',
      plain: true,
      render: (t) =>
        canWrite && t.status === 'active' ? (
          <Button variant="light" color="red" onClick={() => setRevoking(t)} aria-label={`Revoke ${t.name}`}>
            Revoke
          </Button>
        ) : null,
    },
  ];
  const create = canWrite && (
    <Button leftSection={<IconPlus size={16} />} onClick={() => setCreating(true)} disabled={!info.data}>
      Create token
    </Button>
  );

  return (
    <>
      <PageHeader title="Tokens" subtitle="For the MCP server and the REST API." actions={canRead && create} />
      {!canRead ? (
        <EmptyState title="Not available" description="Your role does not include tokens:read." />
      ) : (
        <Stack gap="lg">
          <QueryState query={tokens}>
            {() =>
              all.length ? (
                <Stack gap="sm">
                  {admin && (
                    <Group gap="sm" align="flex-end">
                      <Select label="Owner" placeholder="Any" value={owner} onChange={setOwner} data={owners} clearable searchable w={{ base: '100%', sm: 320 }} />
                      {canWrite && owner && active > 0 && (
                        <Button variant="light" color="red" onClick={() => setRevokingAll(true)}>
                          Revoke all of this person
                        </Button>
                      )}
                    </Group>
                  )}
                  {rows.length ? <PagedRecords key={owner} label="Tokens" testId="token-row" columns={columns} rows={rows} rowKey={(t) => t.id} /> : <Text c="dimmed">No tokens of this person.</Text>}
                </Stack>
              ) : (
                <EmptyState icon={<IconKey size={26} />} title="No tokens" description="Create a token for an agent or a CI job." />
              )
            }
          </QueryState>
          <Card withBorder padding="md" component="section">
            <Stack gap="xs">
              <Title order={2} fz={18}>
                Connect an MCP client
              </Title>
              <Text size="sm" className="fc-break">
                Endpoint: {mcpUrl(window.location.origin)}. Replace {TOKEN_PLACEHOLDER} with a token.
              </Text>
              <McpClientConfig />
            </Stack>
          </Card>
          <Card withBorder padding="md" component="section">
            <Stack gap="xs">
              <Title order={2} fz={18}>
                Use a token with kubectl
              </Title>
              <PipelineHint />
            </Stack>
          </Card>
        </Stack>
      )}
      {creating && info.data && (
        <CreateTokenDialog
          path={`${API}/tokens`}
          settings={info.data.tokens}
          choices={info.data.tokens.permissions}
          note="The token has your groups of today. It loses a group when you do, and it never gains one. It reaches your own clusters and those that your teams own. It stops working when your organisation no longer confirms your account, which the console checks every hour. For work without a person use the token of a robot."
          onCreated={() => void queryClient.invalidateQueries({ queryKey: qk.tokens })}
          onClose={closeCreate}
        />
      )}
      {revokingAll && owner && <RevokeAllDialog owner={owner} count={active} onClose={() => setRevokingAll(false)} />}
      {revoking && <RevokeTokenDialog token={revoking} onClose={() => setRevoking(null)} />}
    </>
  );
}
