import { ME_PATH } from '@franshub/ui-shell';

/**
 * The shared shell reads `/api/v1/me` in the platform's shape; the console answers with a flat permission list and
 * its own sign-in names. Only the exact path the shell asks for is translated.
 */
export function toShellMe(body: unknown): unknown {
  if (!body || typeof body !== 'object') return body;
  const me = body as Record<string, unknown>;
  if (!Array.isArray(me.permissions)) return body;
  const method = me.authMethod;
  return {
    ...me,
    kind: method === 'managedToken' ? 'apiToken' : method === 'staticToken' ? 'token' : 'user',
    authMethod: method === 'browser' ? 'session' : method,
    permissions: { global: me.permissions, scopes: {}, allScopes: [] },
  };
}

export function installMeAdapter(): () => void {
  const original = globalThis.fetch;
  const adapted: typeof fetch = async (input, init) => {
    const res = await original(input, init);
    if (input !== ME_PATH || !res.ok) return res;
    const body: unknown = await res.json();
    return new Response(JSON.stringify(toShellMe(body)), { status: res.status, headers: { 'Content-Type': 'application/json' } });
  };
  globalThis.fetch = adapted;
  return () => {
    globalThis.fetch = original;
  };
}
