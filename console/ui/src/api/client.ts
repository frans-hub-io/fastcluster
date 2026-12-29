import { ApiError, apiErrorFrom, apiFetch, loginUrl } from '@franshub/ui-shell';

export { ApiError };

export const API = '/api/v1';

const retryAfter = new WeakMap<object, number>();
let unauthorized: ((loginHref: string) => void) | null = null;

/** What to do when a request finds the session gone. */
export function onUnauthorized(handler: ((loginHref: string) => void) | null): void {
  unauthorized = handler;
}

export function retryAfterMs(err: unknown): number | undefined {
  return typeof err === 'object' && err !== null ? retryAfter.get(err) : undefined;
}

export type Query = Record<string, string | number | null | undefined>;

export function withQuery(path: string, query: Query): string {
  const params = new URLSearchParams();
  for (const [k, v] of Object.entries(query)) {
    if (v === undefined || v === null || v === '') continue;
    params.set(k, String(v));
  }
  const s = params.toString();
  return s ? `${path}?${s}` : path;
}

export async function request<T>(path: string, init?: RequestInit & { json?: unknown }): Promise<T> {
  const { json, ...rest } = init ?? {};
  const headers = new Headers(rest.headers);
  headers.set('Accept', 'application/json');
  let body = rest.body;
  if (json !== undefined) {
    headers.set('Content-Type', 'application/json');
    body = JSON.stringify(json);
  }
  const res = await apiFetch(path, { ...rest, cache: 'no-store', headers, body });
  if (res.status === 401) {
    const { pathname, search } = window.location;
    unauthorized?.(loginUrl(`${pathname}${search}`));
    throw new ApiError(401, { code: 'unauthorized', message: 'Sign in again.' });
  }
  if (!res.ok) {
    const err = await apiErrorFrom(res);
    const header = res.headers.get('Retry-After');
    if (header !== null && /^\d{1,4}$/.test(header.trim())) retryAfter.set(err, Number(header) * 1000);
    throw err;
  }
  const text = await res.text();
  if (!text) return undefined as T;
  try {
    return JSON.parse(text) as T;
  } catch {
    throw new ApiError(res.status, { code: 'bad_answer', message: 'The server answer could not be read.' });
  }
}

export function errorMessage(e: unknown): string {
  if (e instanceof ApiError) {
    const d = e.details as { limit?: unknown; max?: unknown; used?: unknown } | null | undefined;
    if (e.code === 'limit_exceeded' && d && typeof d.limit === 'string') return `${e.message}. Used ${String(d.used)} of ${String(d.max)}.`;
    return e.message;
  }
  return e instanceof Error ? e.message : String(e);
}
