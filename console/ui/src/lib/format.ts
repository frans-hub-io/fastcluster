const DATE = new Intl.DateTimeFormat('en-GB', { day: 'numeric', month: 'short', year: 'numeric', hour: '2-digit', minute: '2-digit', timeZoneName: 'short' });
const RELATIVE = new Intl.RelativeTimeFormat('en', { numeric: 'always', style: 'short' });

export function formatDateTime(value: string | Date | null | undefined): string {
  if (!value) return '—';
  const d = new Date(value);
  return Number.isNaN(d.getTime()) ? String(value) : DATE.format(d);
}

export function formatRelative(value: string | Date | null | undefined, now = Date.now()): string {
  if (!value) return '—';
  const at = new Date(value).getTime();
  if (Number.isNaN(at)) return String(value);
  const s = Math.round((at - now) / 1000);
  const abs = Math.abs(s);
  if (abs < 60) return RELATIVE.format(s, 'second');
  if (abs < 3600) return RELATIVE.format(Math.trunc(s / 60), 'minute');
  if (abs < 2 * 86_400) return RELATIVE.format(Math.trunc(s / 3600), 'hour');
  return RELATIVE.format(Math.trunc(s / 86_400), 'day');
}

/** A `datetime-local` value, in the browser's time zone, as the RFC 3339 time the API takes. */
export function toInstant(value: string): string {
  const d = new Date(value);
  return value && !Number.isNaN(d.getTime()) ? d.toISOString() : '';
}

/** An owner that is not a person is named with its kind. */
export function ownerText(c: { owner: string; ownerKind: 'User' | 'Team' | 'Robot' }): string {
  return c.ownerKind === 'User' ? c.owner : `${c.owner} (${c.ownerKind.toLowerCase()})`;
}
