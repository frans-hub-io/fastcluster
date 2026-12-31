export const DOCS_URL = 'https://github.com/frans-hub-io/fastcluster';
export const INSTALL_URL = `${DOCS_URL}/blob/main/docs/releases.md#install-the-program`;
export const PIPELINES_URL = `${DOCS_URL}/blob/main/docs/pipelines-and-agents.md`;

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

/** The form for a new cluster with the settings of this one. Its name stays free to choose. */
export function againPath(c: { name: string; profile?: string | null; team?: string | null; ownerKind: string; kubernetesVersion?: string | null }): string | null {
  if (!c.profile) return null;
  const q = new URLSearchParams({ like: c.name, profile: c.profile });
  if (c.team) q.set('team', c.team);
  if (c.ownerKind === 'Team') q.set('for', 'team');
  if (c.kubernetesVersion) q.set('version', c.kubernetesVersion);
  return `/new?${q.toString()}`;
}
