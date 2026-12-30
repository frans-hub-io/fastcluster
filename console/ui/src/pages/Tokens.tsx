import { EmptyState, useCan } from '@franshub/ui-shell';
import { Alert, Badge, Button, Card, Checkbox, Group, NumberInput, SegmentedControl, Select, Stack, Text, TextInput, Title } from '@mantine/core';
import { notifications } from '@mantine/notifications';
import { useQueryClient } from '@tanstack/react-query';
import { IconKey, IconPlus } from '@tabler/icons-react';
import { useCallback, useState, type SyntheticEvent } from 'react';
import { API, errorMessage, request } from '../api/client';
import { qk, useInfo, useRevokeAllTokens, useRevokeToken, useTokens } from '../api/hooks';
import type { CreatedToken, Info, Token } from '../api/types';
import { CodeValue } from '../components/Copy';
import { Dialog } from '../components/Dialog';
import { PageHeader } from '../components/PageHeader';
import { QueryState } from '../components/QueryState';
import { PagedRecords, type Column } from '../components/Records';
import { useCloseOnLeave } from '../components/useCloseOnLeave';
import { useAnywhere } from '../lib/access';
import { formatDateTime, formatRelative } from '../lib/format';
import { mcpConfig, mcpUrl, TOKEN_PLACEHOLDER, type McpFlavor } from '../lib/mcpConfig';
import { tokenDescriptionError, tokenNameError } from '../lib/names';

function McpClientConfig({ token }: { token?: string }) {
  const [flavor, setFlavor] = useState<McpFlavor>('mcpServers');
  return (
    <Stack gap="xs">
      <SegmentedControl
        aria-label="MCP client format"
        value={flavor}
        onChange={setFlavor}
        data={[
          { value: 'mcpServers', label: 'mcpServers' },
          { value: 'vscode', label: 'VS Code' },
        ]}
        w={{ base: '100%', sm: 260 }}
      />
      <CodeValue value={mcpConfig(window.location.origin, token ?? TOKEN_PLACEHOLDER, flavor)} label={token ? 'MCP configuration with token' : 'MCP configuration'} copyLabel="Copy configuration" testId="mcp-config" />
    </Stack>
  );
}

/** The token value lives only in this dialog's state. It is not put into the query or mutation cache. */
function CreateDialog({ settings, choices, onClose }: { settings: Info['tokens']; choices: Info['tokens']['permissions']; onClose: () => void }) {
  const queryClient = useQueryClient();
  const [name, setName] = useState('');
  const [description, setDescription] = useState('');
  const [days, setDays] = useState<number | string>(settings.defaultDays);
  const [permissions, setPermissions] = useState(() => choices.filter((p) => p.default && p.name !== 'clusters:connect').map((p) => p.name));
  const [created, setCreated] = useState<CreatedToken | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  useCloseOnLeave(onClose);

  const nameProblem = tokenNameError(name);
  const descriptionProblem = tokenDescriptionError(description);
  const daysOk = typeof days === 'number' && Number.isInteger(days) && days >= 1 && days <= settings.maxDays;
  const ready = !nameProblem && !descriptionProblem && daysOk && permissions.length > 0;

  const submit = async (e: SyntheticEvent) => {
    e.preventDefault();
    if (!ready || busy) return;
    setBusy(true);
    setError(null);
    try {
      const body = { name: name.trim(), permissions, expiresInDays: days, ...(description.trim() ? { description: description.trim() } : {}) };
      setCreated(await request<CreatedToken>(`${API}/tokens`, { method: 'POST', json: body }));
      void queryClient.invalidateQueries({ queryKey: qk.tokens });
    } catch (err) {
      setError(errorMessage(err));
    }
    setBusy(false);
  };

  if (created) {
    return (
      <Dialog title="Token created" onClose={onClose} locked>
        <Stack gap="sm">
          <Alert color="yellow" title="Copy the token now">
            It is shown only once. It expires {formatDateTime(created.info.expiresAt)}.
          </Alert>
          <CodeValue value={created.token} label="Token" copyLabel="Copy token" testId="token-value" />
          <Title order={3} fz={16}>
            MCP client configuration
          </Title>
          <Text size="sm" c="dimmed">
            It contains the token. Keep it as safe as the token.
          </Text>
          <McpClientConfig token={created.token} />
          <Group justify="flex-end">
            <Button onClick={onClose}>I have stored it</Button>
          </Group>
        </Stack>
      </Dialog>
    );
  }

  return (
    <Dialog title="Create a token" onClose={onClose}>
      <form onSubmit={(e) => void submit(e)} noValidate>
        <Stack gap="sm">
          <TextInput label="Name" placeholder="ci-agent" value={name} onChange={(e) => setName(e.currentTarget.value)} error={name && nameProblem} autoComplete="off" required data-autofocus />
          <TextInput label="Description" description="Optional" value={description} onChange={(e) => setDescription(e.currentTarget.value)} error={descriptionProblem} autoComplete="off" />
          <NumberInput
            label="Expires in, days"
            description={`1 to ${String(settings.maxDays)}`}
            min={1}
            max={settings.maxDays}
            allowDecimal={false}
            allowNegative={false}
            value={days}
            onChange={setDays}
            error={!daysOk && `Between 1 and ${String(settings.maxDays)}.`}
            hideControls
          />
          <Checkbox.Group label="Permissions" value={permissions} onChange={setPermissions} error={permissions.length === 0 && 'Choose at least one.'}>
            <Stack gap={4} mt={6}>
              {choices.map((p) => (
                <Checkbox key={p.name} value={p.name} label={p.name} description={p.description} className="fc-check" />
              ))}
            </Stack>
          </Checkbox.Group>
          <Text size="sm" c="dimmed">
            The token has your groups of today. It loses a group when you do, and it never gains one. It reaches only your own clusters.
          </Text>
          {permissions.includes('clusters:connect') && (
            <Alert color="yellow">With clusters:connect, this token can download the kubeconfig of your clusters.</Alert>
          )}
          {error && (
            <Alert color="red" title="The token was not created" role="alert">
              {error}
            </Alert>
          )}
          <Group justify="flex-end" gap="xs">
            <Button variant="default" onClick={onClose}>
              Cancel
            </Button>
            <Button type="submit" disabled={!ready} loading={busy}>
              Create
            </Button>
          </Group>
        </Stack>
      </form>
    </Dialog>
  );
}

const STATUS_COLOR: Record<Token['status'], string> = { active: 'green', expired: 'gray', revoked: 'red' };

function RevokeDialog({ token, onClose }: { token: Token; onClose: () => void }) {
  const revoke = useRevokeToken();
  return (
    <Dialog title="Revoke the token" onClose={onClose}>
      <Stack gap="sm">
        <Text size="sm" className="fc-break">
          <b>{token.name}</b> of {token.owner} stops working. This cannot be undone.
        </Text>
        {revoke.isError && (
          <Alert color="red" title="Not revoked" role="alert">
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
              revoke.mutate(token.id, {
                onSuccess: () => {
                  notifications.show({ color: 'green', message: 'Token revoked' });
                  onClose();
                },
              })
            }
          >
            Revoke token
          </Button>
        </Group>
      </Stack>
    </Dialog>
  );
}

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
        </Stack>
      )}
      {creating && info.data && <CreateDialog settings={info.data.tokens} choices={info.data.tokens.permissions.filter((p) => info.data.features.keep || p.name !== 'clusters:update')} onClose={closeCreate} />}
      {revokingAll && owner && <RevokeAllDialog owner={owner} count={active} onClose={() => setRevokingAll(false)} />}
      {revoking && <RevokeDialog token={revoking} onClose={() => setRevoking(null)} />}
    </>
  );
}
