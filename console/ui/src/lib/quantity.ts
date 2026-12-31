const BINARY: Record<string, bigint> = { Ki: 1n << 10n, Mi: 1n << 20n, Gi: 1n << 30n, Ti: 1n << 40n, Pi: 1n << 50n, Ei: 1n << 60n };
const DECIMAL: Record<string, number> = { n: -9, u: -6, m: -3, '': 0, k: 3, M: 6, G: 9, T: 12, P: 15, E: 18 };

/** A Kubernetes quantity in thousandths, rounded up as the server does; `null` when it cannot be read. */
export function parseMilli(raw: string): bigint | null {
  const m = /^\+?(\d*)(?:\.(\d*))?([A-Za-z]{0,2}|[eE]-?\d{1,2})$/.exec(raw);
  if (!m) return null;
  const [, int = '', frac = '', suffix = ''] = m;
  if (!int && !frac) return null;
  let mul = 1n;
  let div = 10n ** BigInt(frac.length);
  const binary = BINARY[suffix];
  const exp = /^[eE]-?\d+$/.test(suffix) ? Number(suffix.slice(1)) : DECIMAL[suffix];
  if (binary !== undefined) mul = binary;
  else if (exp === undefined || Math.abs(exp) > 18) return null;
  else if (exp >= 0) mul = 10n ** BigInt(exp);
  else div *= 10n ** BigInt(-exp);
  return (BigInt(`0${int}${frac}`) * mul * 1000n + div - 1n) / div;
}

/** Share of `total` that `used` takes, 0 to 100; `null` when either cannot be read. */
export function percent(used: string | null | undefined, total: string | number | null | undefined): number | null {
  if (used === null || used === undefined || total === null || total === undefined) return null;
  const u = parseMilli(used);
  const t = parseMilli(String(total));
  if (u === null || t === null || t <= 0n) return null;
  return Math.min(100, Math.max(0, Number((u * 1000n) / t) / 10));
}

/** The same without an upper end, as text: budgets can be more than the nodes have. */
export function ratio(part: string, whole: string): string {
  const p = parseMilli(part);
  const w = parseMilli(whole);
  return p === null || w === null || w <= 0n ? '—' : `${String(Math.round(Number((p * 1000n) / w) / 10))} %`;
}

/** The same amount for reading and comparing: 3750m is 3.75, and 7680Mi is 7.5Gi. */
export function readable(raw: string): string {
  const cpu = /^(\d+)m$/.exec(raw);
  if (cpu) return String(Math.round(Number(cpu[1]) / 10) / 100);
  const bytes = /^(\d+)(Ki|Mi|Gi|Ti)$/.exec(raw);
  if (!bytes) return raw;
  const units = ['Ki', 'Mi', 'Gi', 'Ti', 'Pi'];
  let n = Number(bytes[1]);
  let i = units.indexOf(bytes[2] ?? '');
  while (n >= 1024 && i < units.length - 1) {
    n /= 1024;
    i++;
  }
  return `${String(Math.round(n * 10) / 10)}${units[i] ?? ''}`;
}
