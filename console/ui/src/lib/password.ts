export const MIN_PASSWORD = 12;

export interface NewPassword {
  password: string;
  repeated: string;
}

export const NO_PASSWORD: NewPassword = { password: '', repeated: '' };

export function newPasswordProblem({ password, repeated }: NewPassword): { short: string | null; different: string | null } {
  return {
    short: Array.from(password).length < MIN_PASSWORD ? `At least ${String(MIN_PASSWORD)} characters` : null,
    different: repeated && repeated !== password ? 'The two passwords differ' : null,
  };
}

export function passwordReady(v: NewPassword): boolean {
  const { short, different } = newPasswordProblem(v);
  return !short && !different && v.repeated !== '';
}

/** Where a sign-in goes on: a path of this console and nothing else. */
export function returnPath(loginHref: string): string {
  const path = new URL(loginHref, window.location.origin).searchParams.get('return') ?? '/';
  const target = new URL(path, window.location.origin);
  return path.startsWith('/') && target.origin === window.location.origin ? `${target.pathname}${target.search}` : '/';
}
