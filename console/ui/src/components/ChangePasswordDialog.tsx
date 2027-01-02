import { Alert, Button, Group, PasswordInput, Stack, Text } from '@mantine/core';
import { notifications } from '@mantine/notifications';
import { useState, type SyntheticEvent } from 'react';
import { errorMessage } from '../api/client';
import { useChangePassword } from '../api/hooks';
import { NO_PASSWORD, passwordReady } from '../lib/password';
import { Dialog } from './Dialog';
import { PasswordFields } from './PasswordFields';

export function ChangePasswordDialog({ onClose }: { onClose: () => void }) {
  const change = useChangePassword();
  const [password, setPassword] = useState('');
  const [next, setNext] = useState(NO_PASSWORD);
  const ready = password !== '' && passwordReady(next);
  const submit = (e: SyntheticEvent) => {
    e.preventDefault();
    if (!ready) return;
    change.mutate(
      { password, newPassword: next.password },
      {
        onSuccess: () => {
          notifications.show({ color: 'green', message: 'Password changed' });
          onClose();
        },
      },
    );
  };
  return (
    <Dialog title="Change the password" onClose={onClose}>
      <form onSubmit={submit} noValidate>
        <Stack gap="sm">
          <Text size="sm">You are signed out of every other browser. Your tokens go on.</Text>
          <PasswordInput label="Present password" value={password} onChange={(e) => setPassword(e.currentTarget.value)} autoComplete="current-password" data-autofocus required />
          <PasswordFields value={next} onChange={setNext} />
          {change.isError && (
            <Alert color="red" title="The password was not changed" role="alert">
              {errorMessage(change.error)}
            </Alert>
          )}
          <Group justify="flex-end" gap="xs">
            <Button variant="default" onClick={onClose}>
              Cancel
            </Button>
            <Button type="submit" disabled={!ready} loading={change.isPending}>
              Change password
            </Button>
          </Group>
        </Stack>
      </form>
    </Dialog>
  );
}
