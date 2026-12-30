import { readFile } from 'node:fs/promises';
import type { Page } from '@playwright/test';
import { expect, test } from './console-guard';
import { check, setTheme, shot, visit } from './helpers';

const TOKEN = 'fc_mock-token-value-0123456789abcdef';

async function stored(page: Page): Promise<string> {
  return page.evaluate(() => JSON.stringify([window.localStorage, window.sessionStorage].map((s) => Object.keys(s).map((k) => s.getItem(k)))) + window.location.href);
}

async function nav(page: Page, name: string): Promise<void> {
  if ((page.viewportSize()?.width ?? 0) < 900) {
    await page.getByTestId('nav-burger').click();
    await page.getByRole('dialog').getByRole('link', { name }).click();
    await expect(page.getByRole('dialog')).toHaveCount(0);
  } else {
    await page.getByRole('navigation', { name: 'Main' }).getByRole('link', { name }).click();
  }
}

for (const theme of ['dark', 'light'] as const) {
  test.describe(`${theme} theme`, () => {
    test.beforeEach(async ({ page }) => {
      await setTheme(page, theme);
    });

    test('create a cluster, see it ready, download the kubeconfig, delete it', async ({ page, consoleGuard }) => {
      consoleGuard.allow(/status of 404 .*clusters\/web-preview/);
      await visit(page, '/');
      await expect(page.locator('html')).toHaveAttribute('data-mantine-color-scheme', theme);
      await expect(page.getByTestId('cluster-row')).toHaveCount(4);
      await check(page, 'clusters');
      await shot(page, 'clusters');

      await page.getByRole('link', { name: 'New cluster' }).click();
      await page.getByRole('textbox', { name: /^Name/ }).fill('web-preview');
      await expect(page.getByRole('button', { name: 'Create cluster' })).toBeDisabled();
      await page.getByRole('combobox', { name: 'Team' }).click();
      await page.getByRole('option', { name: 'No team' }).click();
      await check(page, 'new cluster');
      await shot(page, 'new-cluster');
      await page.getByRole('button', { name: 'Create cluster' }).click();

      await expect(page.getByTestId('phase')).toHaveText('Provisioning');
      await shot(page, 'cluster-provisioning');
      await expect(page.getByTestId('phase')).toHaveText('Ready');
      await expect(page.getByTestId('event-row').first()).toContainText('Virtual cluster is ready');
      await check(page, 'cluster');
      await shot(page, 'cluster-ready');

      await page.getByRole('button', { name: 'Kubeconfig' }).click();
      await check(page, 'kubeconfig warning');
      await shot(page, 'kubeconfig-warning');
      await page.getByRole('button', { name: 'Get temporary kubeconfig' }).click();
      await expect(page.getByTestId('kubeconfig-ready')).toContainText('It expires');
      await check(page, 'kubeconfig ready');
      await shot(page, 'kubeconfig-ready');
      const download = page.waitForEvent('download');
      await page.getByRole('button', { name: 'Download file' }).click();
      const file = await download;
      expect(file.suggestedFilename()).toBe('web-preview.kubeconfig.yaml');
      expect(await readFile(await file.path(), 'utf8')).toContain('kind: Config');
      expect(await stored(page)).not.toContain('kind: Config');
      await page.getByRole('button', { name: 'Done' }).click();

      await expect(page.getByRole('button', { name: 'Keep' })).toHaveCount(0);
      await page.getByRole('button', { name: 'Delete' }).click();
      await page.getByRole('textbox', { name: /Type the cluster name/ }).fill('web-preview');
      await check(page, 'delete');
      await shot(page, 'delete');
      await page.getByRole('button', { name: 'Delete cluster' }).click();
      await expect(page.getByTestId('phase')).toHaveText('Deleting');
      await shot(page, 'cluster-deleting');
      await expect(page.getByText('web-preview is deleted')).toBeVisible();
      await check(page, 'deleted');
    });

    test('create a token and revoke it', async ({ page }) => {
      await visit(page, '/tokens');
      await expect(page.getByTestId('token-row')).toHaveCount(2);
      await check(page, 'tokens');
      await shot(page, 'tokens');
      await page.getByRole('button', { name: 'Create token' }).click();
      await page.getByRole('textbox', { name: /^Name/ }).fill('agent');
      await expect(page.getByRole('checkbox', { name: /clusters:connect/ })).not.toBeChecked();
      await check(page, 'token form');
      await shot(page, 'token-form');
      await page.getByRole('button', { name: 'Create', exact: true }).click();
      await expect(page.getByTestId('token-value')).toHaveText(TOKEN);
      await check(page, 'token created');
      await shot(page, 'token-created');
      expect(await stored(page)).not.toContain(TOKEN);
      await page.getByRole('button', { name: 'I have stored it' }).click();
      await expect(page.locator('body')).not.toContainText(TOKEN);

      await page.getByRole('combobox', { name: 'Owner' }).click();
      await page.getByRole('option', { name: 'alex@example.com' }).click();
      await expect(page.getByTestId('token-row')).toHaveCount(2);
      await check(page, 'tokens of a person');
      await shot(page, 'tokens-owner');
      await page.getByRole('button', { name: 'Revoke all of this person' }).click();
      await check(page, 'revoke all');
      await shot(page, 'revoke-all');
      await page.getByRole('button', { name: 'Cancel' }).click();
      await page.getByRole('button', { name: 'Revoke agent' }).click();
      await check(page, 'revoke');
      await shot(page, 'revoke');
      await page.getByRole('button', { name: 'Revoke token' }).click();
      await expect(page.getByRole('button', { name: 'Revoke agent' })).toHaveCount(0);
    });

    test('audit and about as an administrator', async ({ page }) => {
      await visit(page, '/');
      await nav(page, 'Audit');
      await expect(page.getByTestId('audit-row')).toHaveCount(4);
      await check(page, 'audit');
      await shot(page, 'audit');
      await page.getByRole('button', { name: 'Load older events' }).click();
      await expect(page.getByTestId('audit-row')).toHaveCount(6);
      await nav(page, 'About');
      await expect(page.getByRole('heading', { name: 'Your access' })).toBeVisible();
      await check(page, 'about');
      await shot(page, 'about');
    });

    test('usage and overview as an administrator', async ({ page }) => {
      await visit(page, '/');
      await nav(page, 'Overview');
      await expect(page.getByTestId('idle')).toContainText('checkout-tests');
      await check(page, 'overview');
      await shot(page, 'overview');
      await nav(page, 'Usage');
      await expect(page.getByTestId('quota')).toBeVisible();
      await check(page, 'usage mine');
      await shot(page, 'usage-mine');
      await page.getByText('All', { exact: true }).click();
      await expect(page.getByTestId('usage-subject')).toHaveCount(6);
      await check(page, 'usage all');
      await shot(page, 'usage-all');
      await page.getByRole('link', { name: 'sam@example.com' }).click();
      await expect(page.getByRole('heading', { name: 'Quota of sam@example.com' })).toBeVisible();
      await check(page, 'usage person');
      await shot(page, 'usage-person');
    });

    test('a team lead sees the team, and a team limit refuses a profile', async ({ page }) => {
      await visit(page, '/?mockRole=lead');
      await expect(page.getByTestId('cluster-row')).toHaveCount(2);
      await check(page, 'lead clusters');
      await shot(page, 'lead-clusters');
      await page.goto('/usage?scope=team%3Apayments');
      await expect(page.getByTestId('usage-member')).toHaveCount(2);
      await check(page, 'usage team');
      await shot(page, 'usage-team');
      await visit(page, '/new');
      await page.getByRole('combobox', { name: 'Team' }).click();
      await page.getByRole('option', { name: 'payments' }).click();
      await expect(page.getByTestId('profile-large')).toContainText('the team payments has 20Gi left');
      await check(page, 'new cluster in a team');
      await shot(page, 'new-cluster-team');
    });

    test('a member sees totals only', async ({ page }) => {
      await visit(page, '/?mockRole=developer');
      await page.goto('/usage?scope=team%3Apayments');
      await expect(page.getByText(/visible to the leads of the team/)).toBeVisible();
      await expect(page.locator('body')).not.toContainText('sam@example.com');
      await check(page, 'usage member');
      await shot(page, 'usage-member');
    });

    test('many clusters: pages, search, and what the overview leaves out', async ({ page }) => {
      await visit(page, '/');
      await expect(page.getByTestId('cluster-row')).toHaveCount(4);
      await page.evaluate(() => {
        const key = 'fastcluster-mock-state';
        const state = JSON.parse(window.sessionStorage.getItem(key) ?? '{}') as { clusters: { name: string; phase: string }[] };
        const blocked = state.clusters.find((c) => c.phase === 'Blocked');
        if (blocked) for (let i = 0; i < 40; i++) state.clusters.push({ ...blocked, name: `load-test-${String(i).padStart(2, '0')}` });
        window.sessionStorage.setItem(key, JSON.stringify(state));
      });
      await visit(page, '/');
      await expect(page.getByTestId('page-range')).toHaveText('1–25 of 44');
      await check(page, 'many clusters');
      await shot(page, 'clusters-many');
      await page.getByRole('textbox', { name: 'Search by name' }).fill('test-3');
      await expect(page.getByTestId('cluster-row')).toHaveCount(10);
      await check(page, 'cluster search');
      await shot(page, 'clusters-search');
      await visit(page, '/overview');
      await shot(page, 'overview-many');
      await page.getByRole('link', { name: 'and 31 more: Blocked' }).click();
      await expect(page.getByRole('heading', { name: 'Blocked' })).toBeVisible();
      await check(page, 'blocked list');
      await shot(page, 'usage-blocked');
    });

    test('an auditor sees the usage and gets no link to a cluster', async ({ page }) => {
      await visit(page, '/?mockRole=auditor');
      await visit(page, '/overview');
      await expect(page.getByTestId('idle')).toContainText('checkout-tests');
      await expect(page.locator('a[href^="/clusters/"]')).toHaveCount(0);
      await check(page, 'auditor overview');
      await shot(page, 'auditor-overview');
    });

    test('the page of a foreign cluster names its owner before a deletion', async ({ page }) => {
      await visit(page, '/clusters/ranking');
      await page.getByRole('button', { name: 'Delete' }).click();
      await expect(page.getByRole('dialog')).toContainText('It belongs to kim@example.com in the team search.');
      await check(page, 'delete foreign');
      await shot(page, 'delete-foreign');
    });

    test('a viewer cannot create', async ({ page }) => {
      await visit(page, '/?mockRole=viewer');
      await expect(page.getByRole('link', { name: 'New cluster' })).toHaveCount(0);
      await expect(page.getByText(/Ask an administrator for the developer role/)).toBeVisible();
      await check(page, 'viewer');
      await shot(page, 'viewer');
      await visit(page, '/new');
      await expect(page.getByText('You cannot create clusters')).toBeVisible();
      await check(page, 'viewer new');
      await shot(page, 'viewer-new');
    });

    test('blocked cluster, not found and missing cluster', async ({ page, consoleGuard }) => {
      consoleGuard.allow(/status of 404/);
      await visit(page, '/clusters/payments-integration-environment-eu');
      await expect(page.getByTestId('phase')).toHaveText('Blocked');
      await check(page, 'blocked');
      await shot(page, 'cluster-blocked');
      await visit(page, '/nowhere');
      await check(page, 'not found');
      await shot(page, 'not-found');
      await visit(page, '/clusters/missing');
      await check(page, 'missing cluster');
      await shot(page, 'cluster-missing');
    });

    test('sign-in, failed sign-in and no SSO', async ({ page, consoleGuard }) => {
      consoleGuard.allow(/status of (401|404)/);
      await visit(page, '/?loginError=no_access');
      await check(page, 'sign-in error');
      await shot(page, 'signin-error');
      await visit(page, '/?mockRole=anon');
      await expect(page.getByRole('link', { name: 'Sign in with single sign-on' })).toBeVisible();
      await check(page, 'sign-in');
      await shot(page, 'signin');
      await visit(page, '/?mockRole=nosso');
      await expect(page.getByRole('heading', { name: 'Sign-in is not configured' })).toBeVisible();
      await check(page, 'no sso');
      await shot(page, 'sso-off');
    });
  });
}

test('header controls take a 44 px touch on a phone', async ({ page }, info) => {
  test.skip(info.project.name !== 'mobile');
  await visit(page, '/');
  for (const control of [page.getByTestId('nav-burger'), page.getByTestId('open-palette-icon'), page.getByTestId('user-menu'), page.locator('header a[aria-label="FastCluster"]')]) {
    const missed = await control.evaluate((el) => {
      const r = el.getBoundingClientRect();
      const x = r.x + r.width / 2;
      const y = r.y + r.height / 2;
      return [-21, 21].filter((d) => !el.contains(document.elementFromPoint(x, y + d))).length;
    });
    expect(missed, await control.evaluate((el) => el.outerHTML.slice(0, 120))).toBe(0);
  }
});

test('360 px: no sideways scroll, and the theme choice is remembered', async ({ page }) => {
  await page.setViewportSize({ width: 360, height: 780 });
  for (const url of ['/', '/new', '/clusters/demo', '/clusters/payments-integration-environment-eu', '/overview', '/usage', '/usage?scope=team%3Apayments', '/usage?scope=all', '/tokens', '/audit', '/about']) {
    await visit(page, url);
    await check(page, `360 ${url}`);
  }
  await expect(page.locator('html')).toHaveAttribute('data-mantine-color-scheme', 'dark');
  await page.getByRole('button', { name: /light|dark|theme|scheme/i }).first().click();
  await expect(page.locator('html')).toHaveAttribute('data-mantine-color-scheme', 'light');
  await page.reload();
  await expect(page.locator('html')).toHaveAttribute('data-mantine-color-scheme', 'light');
});
