const UNIT: Record<string, number> = { h: 3600, d: 86_400 };

/** Seconds of a TTL such as `8h` or `7d`, by the server's rules; `null` when it is not one. */
export function ttlSeconds(ttl: string): number | null {
  const m = /^([1-9]\d{0,5})([hd])$/.exec(ttl);
  return m ? Number(m[1]) * (UNIT[m[2] ?? ''] ?? 0) : null;
}

/** Why `ttl` cannot be used with the largest TTL `max`; `null` when it can. */
export function ttlError(ttl: string, max: string | null | undefined): string | null {
  const s = ttlSeconds(ttl);
  if (s === null) return 'Use hours or days, such as 8h or 7d.';
  const m = max ? ttlSeconds(max) : null;
  if (m !== null && s > m) return `At most ${String(max)}.`;
  return null;
}

/** When a cluster created at `createdAt` with `ttl` ends; `null` when either is missing. */
export function expiryFor(createdAt: string | null | undefined, ttl: string): Date | null {
  const s = ttlSeconds(ttl);
  const c = createdAt ? Date.parse(createdAt) : Number.NaN;
  if (s === null || Number.isNaN(c)) return null;
  const at = new Date(c + s * 1000);
  return Number.isNaN(at.getTime()) ? null : at;
}

/** Why `ttl`, counted from creation, does not extend the cluster; `null` when it does. */
export function extensionError(cluster: { createdAt?: string | null; ttl?: string | null; maxTtl?: string | null }, ttl: string, now = Date.now()): string | null {
  const basic = ttlError(ttl, cluster.maxTtl);
  if (basic) return basic;
  const next = expiryFor(cluster.createdAt, ttl);
  const current = cluster.ttl ? expiryFor(cluster.createdAt, cluster.ttl) : null;
  if (next && ((current && next <= current) || next.getTime() <= now)) return 'It must end later than the current expiry and in the future.';
  return null;
}
