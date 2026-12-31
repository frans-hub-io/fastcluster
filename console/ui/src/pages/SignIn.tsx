import { ApiError, apiErrorFrom, apiFetch, LOGOUT_PATH, ProductName, ThemeToggle } from '@franshub/ui-shell';
import { Alert, Button, Card, Group, Stack, Text, Title } from '@mantine/core';
import { useEffect, useState } from 'react';
import { ClusterMark } from '../components/ClusterMark';
import { Loading } from '../components/QueryState';
import { DOCS_URL } from '../lib/links';

const ERRORS: Record<string, string> = {
  no_access: 'You signed in, but you have no role in this console. Ask an administrator.',
  name_taken: 'Another account already uses your user name in this console. Ask an administrator to release the name.',
  invalid_state: 'The sign-in took too long or was already used. Try again.',
  idp_error: 'The identity provider refused the sign-in.',
  unavailable: 'Sign-in is not available right now. Try again soon.',
  failed: 'The sign-in failed. Try again.',
};

/**
 * Without OIDC every `/auth/*` route answers `sso_disabled`. Signing out without a session is the one that changes
 * nothing when OIDC is on.
 */
async function ssoDisabled(): Promise<boolean> {
  try {
    const res = await apiFetch(LOGOUT_PATH, { method: 'POST' });
    if (res.ok) return false;
    const err: ApiError = await apiErrorFrom(res);
    return err.code === 'sso_disabled';
  } catch {
    return false;
  }
}

export default function SignInPage({ loginHref, errorCode }: { loginHref: string; errorCode: string | null }) {
  const [disabled, setDisabled] = useState<boolean | null>(errorCode === null ? null : false);
  useEffect(() => {
    document.title = 'Sign in · FastCluster';
    if (errorCode === null) void ssoDisabled().then(setDisabled);
  }, [errorCode]);

  return (
    <main className="fc-standalone">
      <Stack gap="lg" className="fc-standalone-body">
        <Group justify="space-between" wrap="nowrap">
          <Group gap="sm" wrap="nowrap">
            <ClusterMark size={28} />
            <Text fw={700} size="lg">
              <ProductName name="FastCluster" />
            </Text>
          </Group>
          <ThemeToggle />
        </Group>
        {disabled === null ? (
          <Loading />
        ) : (
          <Card withBorder padding="lg">
            <Stack gap="md">
              {disabled ? (
                <>
                  <Title order={1} size="h2">
                    Sign-in is not configured
                  </Title>
                  <Text>The web interface needs single sign-on (OIDC), and this console has no identity provider.</Text>
                  <Text>Ask the people who run this console to configure OIDC. Static API tokens still work with the REST API and MCP.</Text>
                  <Button component="a" href={DOCS_URL} target="_blank" rel="noopener noreferrer" variant="default">
                    Read the documentation
                  </Button>
                </>
              ) : (
                <>
                  <Title order={1} size="h2">
                    Sign in
                  </Title>
                  <Text>Your own virtual Kubernetes cluster. Use your organisation account.</Text>
                  {errorCode !== null && (
                    <Alert color="red" title="Sign-in did not work" role="alert">
                      {(Object.hasOwn(ERRORS, errorCode) ? ERRORS[errorCode] : ERRORS.failed)}
                    </Alert>
                  )}
                  <Button component="a" href={loginHref}>
                    Sign in with single sign-on
                  </Button>
                </>
              )}
            </Stack>
          </Card>
        )}
      </Stack>
    </main>
  );
}
