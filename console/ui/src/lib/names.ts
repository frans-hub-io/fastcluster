/** Why the server would refuse a cluster name; `null` when it is fine. */
export function clusterNameError(name: string): string | null {
  if (name.length < 1 || name.length > 40 || !/^[a-z0-9]([a-z0-9-]*[a-z0-9])?$/.test(name)) {
    return '1 to 40 lowercase letters, digits or dashes. Start and end with a letter or digit.';
  }
  if (name.includes('--')) return 'The name cannot have two dashes in a row.';
  return name.endsWith('-system') ? 'The name cannot end with -system.' : null;
}

export function robotNameError(name: string): string | null {
  return /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/.test(name) ? null : '1 to 63 lowercase letters, digits or dashes. Start and end with a letter or digit.';
}

/** The characters that a name of a cluster owner can have. */
export function userNameError(name: string): string | null {
  return /^[A-Za-z0-9][A-Za-z0-9._%+@-]{0,252}$/.test(name) ? null : 'At most 253 letters, digits or . _ % + @ -. Start with a letter or digit.';
}

export function tokenNameError(name: string): string | null {
  return /^[A-Za-z0-9 _.@-]{1,64}$/.test(name.trim()) ? null : '1 to 64 letters, digits, spaces or - _ . @';
}

export function tokenDescriptionError(value: string): string | null {
  const v = value.trim();
  if (new TextEncoder().encode(v).length > 512) return 'At most 512 bytes.';
  return /\p{Cc}/u.test(v) ? 'No control characters.' : null;
}

/** How the list of clusters calls what has no team or no known profile, also in its address. */
export const NO_TEAM = 'No team';
export const NO_PROFILE = 'No profile';
