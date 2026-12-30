import { Alert, Button, Checkbox, Group, NumberInput, SegmentedControl, Stack, Text, TextInput, Title } from '@mantine/core';
import { notifications } from '@mantine/notifications';
import { useState, type SyntheticEvent } from 'react';
import { errorMessage, request } from '../api/client';
import { useRevokeToken } from '../api/hooks';
import type { CreatedToken, Info, Token } from '../api/types';
import { formatDateTime } from '../lib/format';
import { mcpConfig, TOKEN_PLACEHOLDER, type McpFlavor } from '../lib/mcpConfig';
import { tokenDescriptionError, tokenNameError } from '../lib/names';
import { CodeValue } from './Copy';
import { Dialog } from './Dialog';
import { useCloseOnLeave } from './useCloseOnLeave';

export function McpClientConfig({ token }: { token?: string }) {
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

export function PipelineHint() {
  return (
    <Text size="sm" className="fc-break" data-testid="pipeline-hint">
      For kubectl and the program fastcluster in a pipeline or for an agent, set two variables: FC_CONSOLE to {window.location.origin} and FC_TOKEN to the token. The program sends the token to no other console.
    </Text>
  );
}

/** The token value lives only in this dialog's state. It is not put into the query or mutation cache. */
export function CreateTokenDialog({ title = 'Create a token', path, settings, choices, withheld = [], note, onCreated, onClose }: { title?: string; path: string; settings: Pick<Info['tokens'], 'defaultDays' | 'maxDays'>; choices: Info['tokens']['permissions']; withheld?: string[]; note: string; onCreated: () => void; onClose: () => void }) {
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
      setCreated(await request<CreatedToken>(path, { method: 'POST', json: body }));
      onCreated();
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
          <PipelineHint />
          <Group justify="flex-end">
            <Button onClick={onClose}>I have stored it</Button>
          </Group>
        </Stack>
      </Dialog>
    );
  }

  return (
    <Dialog title={title} onClose={onClose}>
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
          {withheld.length > 0 && (
            <Text size="sm" className="fc-break" data-testid="withheld">
              You can give only permissions that you have in the team yourself. Not available: {withheld.join(', ')}.
            </Text>
          )}
          <Text size="sm" c="dimmed">
            {note}
          </Text>
          {permissions.includes('clusters:connect') && (
            <Alert color="yellow">With clusters:connect, this token gives full access to the clusters it reaches and to all data in them.</Alert>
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

export function RevokeTokenDialog({ token, onClose }: { token: Token; onClose: () => void }) {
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
