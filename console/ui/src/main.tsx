import '@mantine/core/styles.css';
import '@mantine/notifications/styles.css';
import '@franshub/ui-shell/styles.css';
import './styles/app.css';
import { applyInitialColorScheme } from '@franshub/ui-shell';
import { setNonce } from 'get-nonce';
import { StrictMode } from 'react';
import { createRoot } from 'react-dom/client';
import { App } from './App';
import { cspNonce } from './lib/cspNonce';
import { installMeAdapter } from './lib/meAdapter';

async function boot(): Promise<void> {
  applyInitialColorScheme();
  const nonce = cspNonce();
  if (nonce) setNonce(nonce);
  if (__MOCKS__) {
    const { startMocks } = await import('./mocks/browser');
    await startMocks();
  }
  installMeAdapter();
  const root = document.getElementById('root');
  if (!root) return;
  createRoot(root).render(
    <StrictMode>
      <App />
    </StrictMode>,
  );
}

void boot();
