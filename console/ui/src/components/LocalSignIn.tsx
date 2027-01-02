import { Alert, Button, PasswordInput, Stack, Text, TextInput } from '@mantine/core';
import { useState, type SyntheticEvent } from 'react';
import { ApiError, errorMessage } from '../api/client';
import { useLocalSignIn } from '../api/hooks';
import { NO_PASSWORD, passwordReady } from '../lib/password';
import { PasswordFields } from './PasswordFields';

/** Name and password. A one-time password asks for a new one, and both go to the server together. */
export function LocalSignIn({ onSignedIn }: { onSignedIn: () => void }) {
  const signIn = useLocalSignIn();
  const [name, setName] = useState('');
  const [password, setPassword] = useState('');
  const [next, setNext] = useState(NO_PASSWORD);
  const [changing, setChanging] = useState(false);
  const error = signIn.error instanceof ApiError && signIn.error.code === 'password_change_required' ? null : signIn.error;
  const submit = (e: SyntheticEvent) => {
    e.preventDefault();
    if (!name || !password || (changing && !passwordReady(next))) return;
    signIn.mutate(
      { name, password, ...(changing ? { newPassword: next.password } : {}) },
      {
        onSuccess: onSignedIn,
        onError: (err) => {
          const code = err instanceof ApiError ? err.code : '';
          if (code === 'password_change_required') setChanging(true);
          if (code === 'wrong_password') {
            setChanging(false);
            setPassword('');
          }
        },
      },
    );
  };
  return (
    <form onSubmit={submit} noValidate aria-label="Sign in with a local account">
      <Stack gap="sm">
        {error && (
          <Alert color="red" title={changing ? 'The password was not changed' : 'Sign-in did not work'} role="alert">
            {errorMessage(error)}
          </Alert>
        )}
        {changing && <Text size="sm">This is a one-time password. Choose your own to go on.</Text>}
        <TextInput label="Name" name="username" value={name} onChange={(e) => setName(e.currentTarget.value)} readOnly={changing} autoComplete="username" autoCapitalize="none" spellCheck={false} required />
        {changing ? (
          <PasswordFields value={next} onChange={setNext} autoFocus />
        ) : (
          <PasswordInput label="Password" name="password" value={password} onChange={(e) => setPassword(e.currentTarget.value)} autoComplete="current-password" required />
        )}
        <Button type="submit" loading={signIn.isPending} disabled={!name || !password || (changing && !passwordReady(next))}>
          {changing ? 'Change password and sign in' : 'Sign in'}
        </Button>
      </Stack>
    </form>
  );
}
