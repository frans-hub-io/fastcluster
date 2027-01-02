import { Alert, Button, Group, MultiSelect, Stack, Text, TextInput } from '@mantine/core';
import { useState, type SyntheticEvent } from 'react';
import { errorMessage } from '../api/client';
import { useAddPerson, useDisableAccount, useResetPassword, useSetGroups } from '../api/hooks';
import type { OneTimePassword } from '../api/types';
import { formatDateTime } from '../lib/format';
import { userNameError } from '../lib/names';
import { CodeValue } from './Copy';
import { Dialog } from './Dialog';

function Actions({ label, color, pending, disabled = false, onClose, onClick }: { label: string; color?: string; pending: boolean; disabled?: boolean; onClose: () => void; onClick?: () => void }) {
  return (
    <Group justify="flex-end" gap="xs">
      <Button variant="default" onClick={onClose}>
        Cancel
      </Button>
      <Button type={onClick ? 'button' : 'submit'} disabled={disabled} loading={pending} onClick={onClick} {...(color ? { color } : {})}>
        {label}
      </Button>
    </Group>
  );
}

function Problem({ title, error }: { title: string; error: unknown }) {
  if (!error) return null;
  return (
    <Alert color="red" title={title} role="alert">
      {errorMessage(error)}
    </Alert>
  );
}

/** The value is only in the state of this dialog. */
function ShowPassword({ made, onClose }: { made: OneTimePassword; onClose: () => void }) {
  return (
    <Dialog title="One-time password" onClose={onClose} locked>
      <Stack gap="sm">
        <Text size="sm" className="fc-break">
          Give it to <b>{made.name}</b> in a safe way. It is shown only now. The first sign-in asks for a password of their own. It works until {formatDateTime(made.validUntil)}.
        </Text>
        <CodeValue value={made.password} label="One-time password" copyLabel="Copy password" testId="one-time-password" />
        <Group justify="flex-end">
          <Button onClick={onClose}>Done</Button>
        </Group>
      </Stack>
    </Dialog>
  );
}

function GroupsInput({ known, value, onChange }: { known: string[]; value: string[]; onChange: (v: string[]) => void }) {
  return (
    <MultiSelect
      label="Groups"
      description="The access rules give roles to these groups."
      data={known}
      value={value}
      onChange={onChange}
      searchable
      clearable
      nothingFoundMessage="No access rule names such a group"
      maxValues={50}
      autoCapitalize="none"
      spellCheck={false}
    />
  );
}

export function AddPersonDialog({ groups: known, onClose }: { groups: string[]; onClose: () => void }) {
  const add = useAddPerson();
  const [name, setName] = useState('');
  const [groups, setGroups] = useState<string[]>([]);
  const problem = userNameError(name);
  if (add.data) return <ShowPassword made={add.data} onClose={onClose} />;
  const submit = (e: SyntheticEvent) => {
    e.preventDefault();
    if (!problem) add.mutate({ name, groups });
  };
  return (
    <Dialog title="Add a person" onClose={onClose}>
      <form onSubmit={submit} noValidate>
        <Stack gap="sm">
          <TextInput
            label="Name"
            description="For the sign-in, and as the owner of clusters. It cannot be changed later."
            value={name}
            onChange={(e) => (setName(e.currentTarget.value), add.reset())}
            error={name && problem}
            autoComplete="off"
            autoCapitalize="none"
            spellCheck={false}
            data-autofocus
            required
          />
          <GroupsInput known={known} value={groups} onChange={setGroups} />
          <Problem title="The person was not added" error={add.error} />
          <Actions label="Add person" pending={add.isPending} disabled={!!problem} onClose={onClose} />
        </Stack>
      </form>
    </Dialog>
  );
}

export function ResetPasswordDialog({ name, disabled, onClose, onDisable }: { name: string; disabled: boolean; onClose: () => void; onDisable: () => void }) {
  const reset = useResetPassword();
  if (reset.data) return <ShowPassword made={reset.data} onClose={onClose} />;
  return (
    <Dialog title="Reset the password" onClose={onClose}>
      <Stack gap="sm">
        <Text size="sm" className="fc-break">
          <b>{name}</b> is signed out of every browser and gets a new one-time password. Their tokens go on.
        </Text>
        {!disabled && (
          <Alert color="yellow" title="Somebody else has used the account?">
            <Stack gap="xs" align="flex-start">
              <Text size="sm">Disable it instead. That revokes the tokens too. Afterwards reset the password, and enable the account.</Text>
              <Button variant="default" onClick={onDisable}>
                Disable the account
              </Button>
            </Stack>
          </Alert>
        )}
        <Problem title="The password was not reset" error={reset.error} />
        <Actions label="Reset password" pending={reset.isPending} onClose={onClose} onClick={() => reset.mutate(name)} />
      </Stack>
    </Dialog>
  );
}

export function GroupsDialog({ name, groups: before, known, onClose }: { name: string; groups: string[]; known: string[]; onClose: () => void }) {
  const change = useSetGroups();
  const [groups, setGroups] = useState(() => before.filter((g) => known.includes(g)));
  const unknown = before.filter((g) => !known.includes(g));
  const submit = (e: SyntheticEvent) => {
    e.preventDefault();
    change.mutate({ name, groups }, { onSuccess: onClose });
  };
  return (
    <Dialog title="Change the groups" onClose={onClose}>
      <form onSubmit={submit} noValidate>
        <Stack gap="sm">
          <Text size="sm" className="fc-break">
            The change counts at once for <b>{name}</b>. Tokens lose the rights of a removed group for good.
          </Text>
          <GroupsInput known={known} value={groups} onChange={setGroups} />
          {unknown.length > 0 && <Alert color="yellow">No access rule names these groups any more, so they go away when you save: {unknown.join(', ')}</Alert>}
          <Problem title="The groups were not changed" error={change.error} />
          <Actions label="Save" pending={change.isPending} onClose={onClose} />
        </Stack>
      </form>
    </Dialog>
  );
}

export function DisableDialog({ name, robotTokens, onClose }: { name: string; robotTokens: number; onClose: () => void }) {
  const disable = useDisableAccount();
  return (
    <Dialog title="Disable the account" onClose={onClose}>
      <Stack gap="sm">
        <Text size="sm" className="fc-break">
          <b>{name}</b> cannot sign in any more, is signed out of every browser, and all their tokens are revoked. A connection to a cluster that is in use now ends within ten minutes. Their clusters and the robots stay.
        </Text>
        {robotTokens > 0 && <Alert color="yellow">Active tokens of robots that this person created end too: {robotTokens}. Pipelines that use them need new ones.</Alert>}
        <Problem title="Disabling did not finish" error={disable.error} />
        <Actions label="Disable" color="red" pending={disable.isPending} onClose={onClose} onClick={() => disable.mutate(name, { onSuccess: onClose })} />
      </Stack>
    </Dialog>
  );
}
