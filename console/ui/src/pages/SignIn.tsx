import { ProductMark, ProductName, ThemeToggle } from '@franshub/ui-shell';
import { Alert, Button, Card, Divider, Group, Stack, Text, Title } from '@mantine/core';
import { useEffect } from 'react';
import { useSignInHelp } from '../api/hooks';
import type { RefusedSignIn } from '../api/types';
import { Groups } from '../components/Groups';
import { LocalSignIn } from '../components/LocalSignIn';
import { Contact } from '../components/Support';
import { Loading } from '../components/QueryState';
import { DOCS_URL } from '../lib/links';
import { loadPage } from '../lib/navigate';
import { returnPath } from '../lib/password';

const ERRORS: Record<string, string> = {
  no_access: 'You signed in, but none of your groups has a role in this console. Ask your administrator for one.',
  name_taken: 'Another account already uses your user name in this console. Ask your administrator to release the name.',
  invalid_state: 'The sign-in took too long or was already used. Try again.',
  idp_error: 'The identity provider refused the sign-in.',
  unavailable: 'Sign-in is not available right now. Try again soon.',
  failed: 'The sign-in failed. Try again.',
};

/** What the identity provider said, so that the person and the administrator see at once which group is missing. */
function Arrived({ refused }: { refused: RefusedSignIn }) {
  return (
    <Stack gap="xs" data-testid="arrived" className="fc-break">
      <div>
        <Text size="xs" c="dimmed">
          Your user name
        </Text>
        <Text size="sm">{refused.name}</Text>
      </div>
      <div>
        <Text size="xs" c="dimmed">
          Your groups, as the identity provider sent them
        </Text>
        <Groups groups={refused.groups} count={refused.groupCount} />
      </div>
      <Text size="sm">Send these to your administrator. After a change of your groups, sign in again.</Text>
    </Stack>
  );
}

export default function SignInPage({ loginHref, errorCode }: { loginHref: string; errorCode: string | null }) {
  const query = useSignInHelp();
  const help = query.data;
  const refused = errorCode === 'no_access' ? help?.refused : null;
  // Without an answer the button of single sign-on is the better guess: it says itself when it does not work.
  const local = help?.local ?? false;
  const oidc = help?.oidc ?? true;
  useEffect(() => {
    document.title = 'Sign in · FastCluster';
  }, []);

  return (
    <main className="fc-standalone">
      <Stack gap="lg" className="fc-standalone-body">
        <Group justify="space-between" wrap="nowrap">
          <Group gap="sm" wrap="nowrap">
            <ProductMark name="FastCluster" size={28} />
            <Text fw={700} size="lg">
              <ProductName name="FastCluster" />
            </Text>
          </Group>
          <ThemeToggle />
        </Group>
        {query.isPending ? (
          <Loading />
        ) : (
          <Card withBorder padding="lg">
            <Stack gap="md">
              {!local && !oidc ? (
                <>
                  <Title order={1} size="h2">
                    Sign-in is not configured
                  </Title>
                  <Text>This console has neither local accounts nor an identity provider, so nobody can sign in to the web interface.</Text>
                  <Text>Ask the people who run this console to configure one of them. Static API tokens still work with the REST API and MCP.</Text>
                  <Button component="a" href={DOCS_URL} target="_blank" rel="noopener noreferrer" variant="default">
                    Read the documentation
                  </Button>
                </>
              ) : (
                <>
                  <Title order={1} size="h2">
                    Sign in
                  </Title>
                  <Text>Your own virtual Kubernetes cluster. {oidc ? 'Use your organisation account' : 'Use your account in this console'}{local && oidc ? ', or an account of this console.' : '.'}</Text>
                  {errorCode !== null && (
                    <Alert color="red" title="Sign-in did not work" role="alert">
                      {(Object.hasOwn(ERRORS, errorCode) ? ERRORS[errorCode] : ERRORS.failed)}
                    </Alert>
                  )}
                  {refused && <Arrived refused={refused} />}
                  {oidc && (
                    <Button component="a" href={loginHref}>
                      {errorCode === null ? 'Sign in with single sign-on' : 'Sign in again'}
                    </Button>
                  )}
                  {local && oidc && <Divider label="or" />}
                  {local && <LocalSignIn onSignedIn={() => loadPage(returnPath(loginHref))} />}
                </>
              )}
              <Contact support={help?.support} />
            </Stack>
          </Card>
        )}
      </Stack>
    </main>
  );
}
