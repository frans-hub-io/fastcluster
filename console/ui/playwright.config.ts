import { defineConfig, devices } from '@playwright/test';

const port = Number(process.env.FASTCLUSTER_E2E_PORT ?? '5193');
const baseURL = `http://127.0.0.1:${String(port)}`;
const desktop = devices['Desktop Chrome'];

export default defineConfig({
  testDir: './e2e',
  timeout: 90_000,
  expect: { timeout: 15_000 },
  fullyParallel: false,
  workers: 2,
  retries: 0,
  reporter: [['list']],
  outputDir: 'test-results',
  use: { baseURL, trace: 'retain-on-failure', screenshot: 'only-on-failure' },
  webServer: {
    command: `npx vite build --mode e2e && node scripts/serve-csp.mjs dist-e2e ${String(port)}`,
    url: baseURL,
    reuseExistingServer: false,
    timeout: 180_000,
  },
  projects: [
    { name: 'mobile', use: { ...desktop, viewport: { width: 390, height: 844 }, hasTouch: true } },
    { name: 'desktop', use: { ...desktop, viewport: { width: 1440, height: 900 } } },
  ],
});
