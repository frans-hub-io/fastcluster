export const DOCS_URL = 'https://github.com/frans-hub-io/fastcluster';

const LABEL = /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/;

/**
 * The address of an application, only for a host name that this cluster can have: `<cluster>.<domain>` or
 * `<label>--<cluster>.<domain>`. The name comes from inside the cluster, so everything else gets no link.
 */
export function applicationUrl(hostname: string, cluster: string): string | null {
  const labels = hostname.split('.');
  const first = labels[0] ?? '';
  const own = first === cluster || first.endsWith(`--${cluster}`);
  if (!own || first.startsWith('xn--') || labels.length < 2 || hostname.length > 253 || !labels.every((l) => LABEL.test(l))) return null;
  try {
    const url = new URL(`https://${hostname}/`);
    return url.hostname === hostname ? url.href : null;
  } catch {
    return null;
  }
}
