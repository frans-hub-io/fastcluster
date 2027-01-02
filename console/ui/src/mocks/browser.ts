import { setupWorker } from 'msw/browser';
import { docsClusters, fleetClusters } from './fixtures';
import { blockedAccounts, handlers, persistMockState } from './handlers';

const ROLE_KEY = 'fastcluster-mock-role';

export async function startMocks(): Promise<void> {
  const query = new URLSearchParams(window.location.search);
  const role = query.get('mockRole');
  if (role) window.sessionStorage.setItem(ROLE_KEY, role);
  const chosen = window.sessionStorage.getItem(ROLE_KEY);
  persistMockState({
    ...(chosen === 'viewer' || chosen === 'developer' || chosen === 'lead' || chosen === 'auditor' || chosen === 'admin' ? { role: chosen } : {}),
    signedOut: chosen === 'anon' || chosen === 'local' || chosen === 'both' || chosen === 'nosso' || chosen === 'refused',
    ssoOff: chosen === 'nosso' || chosen === 'local',
    ...(chosen === 'local' || chosen === 'both' ? { localOn: true } : {}),
    refusedSignIn: chosen === 'refused' ? { name: 'nia@example.com', groups: ['staff', 'payments-interns', 'vpn-users'], groupCount: 3 } : null,
    ...(query.get('mockScene') === 'fleet' ? { clusters: fleetClusters() } : {}),
    ...(query.get('mockScene') === 'blocked' ? { local: blockedAccounts() } : {}),
    ...(query.get('mockScene') === 'docs' ? { clusters: docsClusters() } : {}),
  });
  const worker = setupWorker(...handlers);
  await worker.start({ onUnhandledFrame: 'bypass', quiet: true, serviceWorker: { url: '/mockServiceWorker.js' } });
}
