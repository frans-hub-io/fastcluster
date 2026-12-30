import { setupWorker } from 'msw/browser';
import { handlers, persistMockState } from './handlers';

const ROLE_KEY = 'fastcluster-mock-role';

export async function startMocks(): Promise<void> {
  const role = new URLSearchParams(window.location.search).get('mockRole');
  if (role) window.sessionStorage.setItem(ROLE_KEY, role);
  const chosen = window.sessionStorage.getItem(ROLE_KEY);
  persistMockState({
    ...(chosen === 'viewer' || chosen === 'developer' || chosen === 'lead' || chosen === 'auditor' || chosen === 'admin' ? { role: chosen } : {}),
    signedOut: chosen === 'anon' || chosen === 'nosso',
    ssoOff: chosen === 'nosso',
  });
  const worker = setupWorker(...handlers);
  await worker.start({ onUnhandledFrame: 'bypass', quiet: true, serviceWorker: { url: '/mockServiceWorker.js' } });
}
