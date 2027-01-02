import { PasswordInput } from '@mantine/core';
import { MIN_PASSWORD, newPasswordProblem, type NewPassword } from '../lib/password';

/** A new password, twice. The server has the last word about it. */
export function PasswordFields({ value, onChange, autoFocus = false }: { value: NewPassword; onChange: (v: NewPassword) => void; autoFocus?: boolean }) {
  const { short, different } = newPasswordProblem(value);
  return (
    <>
      <PasswordInput
        label="New password"
        description={`At least ${String(MIN_PASSWORD)} characters. A few words in a row are easy to remember.`}
        value={value.password}
        onChange={(e) => onChange({ ...value, password: e.currentTarget.value })}
        error={value.repeated && short}
        autoComplete="new-password"
        data-autofocus={autoFocus || undefined}
        autoFocus={autoFocus}
        required
      />
      <PasswordInput
        label="New password again"
        value={value.repeated}
        onChange={(e) => onChange({ ...value, repeated: e.currentTarget.value })}
        error={value.repeated.length >= value.password.length && different}
        autoComplete="new-password"
        required
      />
    </>
  );
}
