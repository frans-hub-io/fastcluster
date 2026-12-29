import { ApiError, retryAfterMs } from './client';

export const MAX_BUSY_ATTEMPTS = 4;
const MAX_DELAY_MS = 10_000;

/** The server is busy: the same read may succeed a moment later. */
export function isBusy(err: unknown): boolean {
  return err instanceof ApiError && (err.status === 429 || (err.status === 503 && (err.code === 'busy' || err.code === 'unavailable')));
}

export function retryDelay(failures: number, err: unknown): number {
  const told = retryAfterMs(err);
  if (told !== undefined) return Math.min(told, MAX_DELAY_MS);
  return Math.min(MAX_DELAY_MS, 500 * 2 ** failures);
}

export function shouldRetry(failures: number, err: unknown): boolean {
  if (isBusy(err)) return failures < MAX_BUSY_ATTEMPTS - 1;
  return !(err instanceof ApiError && err.status >= 400 && err.status < 500) && failures < 2;
}
