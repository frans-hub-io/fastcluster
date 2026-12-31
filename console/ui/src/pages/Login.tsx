import { EmptyState } from '@franshub/ui-shell';
import { Alert, Button, Card, Checkbox, Group, Stack, Table, Text, TextInput } from '@mantine/core';
import { useState, type SyntheticEvent } from 'react';
import { ApiError, errorMessage } from '../api/client';
import { useDecideLogin, useFindLogin } from '../api/hooks';
import type { PendingLogin } from '../api/types';
import { AskAdministrator } from '../components/Support';
import { PageHeader } from '../components/PageHeader';
import { useAnywhere } from '../lib/access';
import { formatDateTime } from '../lib/format';

/** The code as the program shows it. */
function grouped(text: string): string {
  const letters = text.toUpperCase().replace(/[^A-Z0-9]/g, '').slice(0, 8);
  return letters.length > 4 ? `${letters.slice(0, 4)}-${letters.slice(4)}` : letters;
}

/** Behind a proxy that does not pass on addresses the console sees only that proxy. */
const known = (login: PendingLogin) => typeof login.sameAddress === 'boolean';

function Details({ login }: { login: PendingLogin }) {
  const rows: [string, string][] = [
    ['Started from', known(login) ? login.address : 'not known'],
    ['Machine', login.client ? `${login.client} (as the program says)` : 'not given'],
    ['Started', formatDateTime(login.startedAt)],
    ['Allows', login.permissions.join(', ')],
    ['Lasts', `${String(login.tokenHours)} hours, or until you revoke the token`],
  ];
  return (
    <Table fz="sm" aria-label="Sign-in">
      <Table.Tbody>
        {rows.map(([label, value]) => (
          <Table.Tr key={label}>
            <Table.Th scope="row" fw={400}>
              {label}
            </Table.Th>
            <Table.Td className="fc-break">{value}</Table.Td>
          </Table.Tr>
        ))}
      </Table.Tbody>
    </Table>
  );
}

export default function LoginPage() {
  const allowed = useAnywhere('tokens:write');
  const find = useFindLogin();
  const decide = useDecideLogin();
  const [code, setCode] = useState('');
  const [own, setOwn] = useState(false);
  const login = find.data;
  const again = () => {
    setOwn(false);
    setCode('');
    find.reset();
    decide.reset();
  };
  const submit = (e: SyntheticEvent) => {
    e.preventDefault();
    setOwn(false);
    find.mutate(code);
  };
  const problem = decide.error ?? find.error;
  const unknown = problem instanceof ApiError && problem.status === 404;

  return (
    <>
      <PageHeader title="Sign in a program" subtitle="For the command fastcluster login, which shows a code in your terminal." />
      {!allowed ? (
        <>
          <EmptyState title="You cannot sign in a program" description="It needs a role that can create tokens." />
          <AskAdministrator />
        </>
      ) : (
        <Card withBorder padding="lg" maw={560}>
          {decide.isSuccess ? (
            <Stack gap="md" role="status" aria-live="polite">
              <Text fw={700}>{decide.variables.confirm ? 'The program is signed in' : 'The sign-in is refused'}</Text>
              <Text size="sm">{decide.variables.confirm ? 'Go back to your terminal. The token is on the page Tokens, where you can revoke it.' : 'The program gets no access.'}</Text>
              <Group>
                <Button variant="default" onClick={again}>
                  Enter another code
                </Button>
              </Group>
            </Stack>
          ) : (
            <Stack gap="md">
              {problem && (
                <Alert color="red" title={unknown ? 'This code does not work' : 'That did not work'} role="alert">
                  {errorMessage(problem)}
                </Alert>
              )}
              {login && !decide.isError ? (
                <>
                  <Alert color="yellow" title="Confirm only what you started yourself">
                    The program will act as you. If somebody sent you this code, refuse it.
                  </Alert>
                  {login.sameAddress !== true && (
                    <Alert color="red" title={known(login) ? 'The program runs at another address' : 'The console cannot tell where the program runs'} role="alert" className="fc-break">
                      <Stack gap="sm">
                        <Text size="sm">
                          {known(login) ? (
                            <>
                              It was started from <b>{login.address}</b>, and this browser has another address. That is normal only when you ran the command on another machine or network.
                            </>
                          ) : (
                            'It could be the machine of somebody else.'
                          )}
                        </Text>
                        <Checkbox
                          className="fc-check"
                          checked={own}
                          onChange={(e) => setOwn(e.currentTarget.checked)}
                          label={known(login) ? `I ran fastcluster login myself on the machine at ${login.address}` : 'I ran fastcluster login myself'}
                        />
                      </Stack>
                    </Alert>
                  )}
                  <Text size="sm">
                    Code <b>{grouped(code)}</b>
                  </Text>
                  <Details login={login} />
                  <Group justify="flex-end" gap="xs">
                    <Button variant="default" disabled={decide.isPending} onClick={() => decide.mutate({ code, confirm: false })}>
                      Refuse
                    </Button>
                    <Button loading={decide.isPending} disabled={login.sameAddress !== true && !own} onClick={() => decide.mutate({ code, confirm: true })}>
                      Confirm sign-in
                    </Button>
                  </Group>
                </>
              ) : (
                <form onSubmit={submit}>
                  <Stack gap="md">
                    <TextInput
                      label="Code"
                      description="Eight letters from your terminal"
                      placeholder="XXXX-XXXX"
                      value={code}
                      onChange={(e) => {
                        find.reset();
                        decide.reset();
                        setCode(grouped(e.currentTarget.value));
                      }}
                      autoComplete="off"
                      autoCapitalize="characters"
                      spellCheck={false}
                      required
                    />
                    <Group justify="flex-end">
                      <Button type="submit" loading={find.isPending} disabled={code.length !== 9}>
                        Continue
                      </Button>
                    </Group>
                  </Stack>
                </form>
              )}
            </Stack>
          )}
        </Card>
      )}
    </>
  );
}
