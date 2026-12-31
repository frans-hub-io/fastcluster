export const DOCS_URL = 'https://github.com/frans-hub-io/fastcluster';

const LABEL = /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/;

/**
 * The address of an application, only for a host name that this cluster can have: `<cluster>.<domain>` or
 * `<label>--<cluster>.<domain>`. The name comes from inside the cluster and the domain from the configuration of the
 * console. Everything else gets no link, and without a domain nothing does.
 */
export function applicationUrl(hostname: string, cluster: string, domain: string | null | undefined): string | null {
  if (!domain || !hostname.endsWith(`.${domain}`) || hostname.length > 253) return null;
  const first = hostname.slice(0, -domain.length - 1);
  const own = first === cluster || first.endsWith(`--${cluster}`);
  if (!own || first.startsWith('xn--') || !LABEL.test(first)) return null;
  try {
    const url = new URL(`https://${hostname}/`);
    return url.hostname === hostname ? url.href : null;
  } catch {
    return null;
  }
}
