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

/** Enters the code of a program that runs somewhere else. */
async function otherAddress(page: Page): Promise<void> {
  await page.evaluate(() => {
    const key = 'fastcluster-mock-state';
    window.sessionStorage.setItem(key, JSON.stringify({ ...JSON.parse(window.sessionStorage.getItem(key) ?? '{}'), loginSameAddress: false }));
  });
  await visit(page, '/login');
  await page.getByRole('textbox', { name: /^Code/ }).fill('BCDFGHJK');
  await page.getByRole('button', { name: 'Continue' }).click();
  await expect(page.getByRole('alert').filter({ hasText: 'The program runs at another address' })).toContainText('203.0.113.24');
  await expect(page.getByRole('button', { name: 'Confirm sign-in' })).toBeDisabled();
}

for (const theme of ['dark', 'light'] as const) {
  test.describe(`${theme} theme`, () => {
    test.beforeEach(async ({ page }) => {
      await setTheme(page, theme);
    });

    test('create a cluster, see it ready, take the kubeconfig, delete it', async ({ page, consoleGuard }) => {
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
      await expect(page.getByTestId('timeline')).toContainText('the virtual cluster is ready');
      await expect(page.getByTestId('health-state')).toHaveText('In order');
      await check(page, 'cluster');
      await shot(page, 'cluster-ready');

      await page.getByRole('button', { name: 'Connect' }).click();
      await expect(page.getByTestId('kubeconfig-ready')).toContainText('The file holds no secret.');
      await check(page, 'connect');
      await shot(page, 'connect');
      const download = page.waitForEvent('download');
      await page.getByRole('button', { name: 'Download file' }).click();
      const file = await download;
      expect(file.suggestedFilename()).toBe('web-preview.kubeconfig.yaml');
      expect(await readFile(await file.path(), 'utf8')).toContain('kind: Config');
      for (const [way, name] of [['Pipeline', 'connect-pipeline'], ['Agent', 'connect-agent']] as const) {
        await page.getByRole('dialog').getByText(way, { exact: true }).click();
        await check(page, name);
        await shot(page, name);
      }
      await page.getByRole('dialog').getByRole('button', { name: /close/i }).click();

      await expect(page.getByTestId('end')).toContainText('when nobody uses it for 1d');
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

    test('a cluster that nobody uses ends soon and is kept', async ({ page }) => {
      await visit(page, '/');
      await expect(page.getByText('if unused').filter({ visible: true }).first()).toBeVisible();
      await check(page, 'clusters with an end');
      await visit(page, '/clusters/demo');
      await expect(page.getByTestId('ends-soon')).toContainText('Nobody uses this cluster.');
      await check(page, 'ends soon');
      await shot(page, 'cluster-ends-soon');
      if ((page.viewportSize()?.width ?? 0) < 500) {
        await page.setViewportSize({ width: 360, height: 800 });
        await check(page, 'ends soon at 360 px');
        await shot(page, 'cluster-ends-soon');
      }
      await page.getByRole('button', { name: 'Keep' }).click();
      await expect(page.getByText('Recorded that you still need this cluster.')).toBeVisible();
      await expect(page.getByTestId('ends-soon')).toHaveCount(0);
      await check(page, 'kept');
      await shot(page, 'cluster-kept');
    });

    test('network of a profile, addresses and refused fields', async ({ page }) => {
      const phone = (page.viewportSize()?.width ?? 0) < 500;
      if (phone) await page.setViewportSize({ width: 360, height: 800 });
      await visit(page, '/clusters/demo');
      await expect(page.locator('html')).toHaveAttribute('data-mantine-color-scheme', theme);
      await expect(page.getByTestId('refused-row')).toHaveCount(2);
      await expect(page.getByTestId('application')).toHaveCount(3);
      await expect(page.getByRole('link', { name: 'web--demo.apps.example.com' })).toHaveAttribute('href', 'https://web--demo.apps.example.com/');
      await check(page, 'addresses and refused fields');
      await shot(page, 'cluster-addresses');
      await page.getByText('Raw details: conditions and events').click();
      await expect(page.getByTestId('condition-row').first()).toBeVisible();
      await check(page, 'raw details');
      await shot(page, 'cluster-raw');
      await visit(page, '/new');
      await expect(page.getByTestId('network')).toContainText('Pods reach the internet, but no private network.');
      await page.getByRole('combobox', { name: 'Team' }).click();
      await page.getByRole('option', { name: 'No team' }).click();
      await page.getByTestId('profile-large').click();
      await expect(page.getByTestId('network')).toContainText('198.51.100.0/24, TCP 5432, UDP 8000–8099');
      await check(page, 'network of a profile');
      await shot(page, 'new-cluster-network');
    });

    test('the start page and the overview of a larger installation', async ({ page }) => {
      const phone = (page.viewportSize()?.width ?? 0) < 500;
      await visit(page, '/?mockScene=fleet');
      await expect(page.getByTestId('attention-row')).toHaveCount(3);
      await expect(page.getByTestId('quota-left')).toBeVisible();
      await check(page, 'start page');
      await shot(page, 'start-admin');
      await page.getByRole('button', { name: 'Show all 6' }).click();
      await expect(page.getByTestId('attention-row')).toHaveCount(6);
      await page.getByRole('button', { name: 'Actions of demo' }).focus();
      await page.keyboard.press('Enter');
      await expect(page.getByRole('menuitem', { name: 'Connect' })).toBeVisible();
      await expect(page.getByRole('menuitem', { name: 'Connect' })).toBeFocused();
      await check(page, 'actions of a cluster');
      await shot(page, 'cluster-menu');
      await page.keyboard.press('Escape');
      await expect(page.getByRole('menu')).toHaveCount(0);
      await page.getByRole('button', { name: 'Actions of demo' }).click();
      await page.getByRole('menuitem', { name: 'Create another like this' }).click();
      await expect(page.getByTestId('like')).toContainText('The settings of demo are chosen.');
      await check(page, 'another cluster');
      await shot(page, 'new-cluster-like');
      await visit(page, '/clusters/billing-migration');
      await expect(page.getByTestId('health')).toContainText('The cluster is paused');
      await check(page, 'paused cluster');
      await shot(page, 'cluster-paused');
      await visit(page, '/overview');
      await expect(page.getByTestId('unused')).toBeVisible();
      await check(page, 'overview of the fleet');
      await shot(page, 'overview-fleet');
      await visit(page, '/usage?scope=team%3Apayments');
      await check(page, 'usage of a team, fleet');
      await shot(page, 'usage-team-fleet');
      if (phone) {
        await page.setViewportSize({ width: 360, height: 800 });
        for (const [url, name] of [['/', 'start-admin'], ['/overview', 'overview-fleet'], ['/clusters/billing-migration', 'cluster-paused'], ['/about', 'about'], ['/usage', 'usage-mine']] as const) {
          await visit(page, url);
          await check(page, `${name} at 360 px`);
          await shot(page, name);
        }
      }
    });

    test('a developer at the start page', async ({ page }) => {
      await visit(page, '/?mockRole=lead');
      await expect(page.getByTestId('attention-row')).toHaveCount(1);
      await check(page, 'start page of a person');
      await shot(page, 'start-lead');
      await visit(page, '/about');
      await expect(page.getByTestId('team-row')).toHaveCount(1);
      await check(page, 'about with teams');
      await shot(page, 'about-lead');
    });

    test('a refused person sees the groups that arrived', async ({ page, consoleGuard }) => {
      consoleGuard.allow(/status of 401/);
      await visit(page, '/?mockRole=refused&loginError=no_access');
      await expect(page.getByTestId('arrived')).toContainText('payments-interns');
      await check(page, 'refused');
      await shot(page, 'no-access');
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

    test('sign in a program with its code', async ({ page }) => {
      await visit(page, '/login');
      await check(page, 'login');
      await shot(page, 'login');
      await page.getByRole('textbox', { name: /^Code/ }).fill('bcdf ghjk');
      await page.getByRole('button', { name: 'Continue' }).click();
      await expect(page.getByRole('table', { name: 'Sign-in' })).toContainText('203.0.113.24');
      await check(page, 'login details');
      await shot(page, 'login-details');
      expect(await stored(page)).not.toContain('BCDF');
      await page.getByRole('button', { name: 'Confirm sign-in' }).click();
      await expect(page.getByText('The program is signed in')).toBeVisible();
      await check(page, 'login confirmed');
      await shot(page, 'login-confirmed');
      await visit(page, '/tokens');
      await expect(page.getByText('fastcluster on sams-laptop')).toBeVisible();
    });

    test('a program at another address needs one more step', async ({ page }) => {
      await visit(page, '/login');
      await otherAddress(page);
      await check(page, 'login elsewhere');
      await shot(page, 'login-elsewhere');
      await page.getByRole('checkbox', { name: /I ran fastcluster login myself/ }).check();
      await page.getByRole('button', { name: 'Confirm sign-in' }).click();
      await expect(page.getByText('The program is signed in')).toBeVisible();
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

    test('a developer creates in a team and hands the cluster over', async ({ page }) => {
      await visit(page, '/?mockRole=developer');
      await visit(page, '/new');
      await page.getByRole('textbox', { name: /^Name/ }).fill('web-preview');
      await page.getByRole('combobox', { name: 'Team' }).click();
      await page.getByRole('option', { name: 'payments' }).click();
      await page.getByText('The team', { exact: true }).click();
      await expect(page.getByText(/does not count against you/)).toBeVisible();
      await check(page, 'new cluster for the team');
      await shot(page, 'new-cluster-for-team');
      await page.getByText('Only me', { exact: true }).click();
      await page.getByRole('button', { name: 'Create cluster' }).click();
      await expect(page.getByTestId('phase')).toHaveText('Ready');
      await check(page, 'own cluster in a team');
      await shot(page, 'cluster-own-in-team');
      await page.getByRole('button', { name: 'Hand over to the team' }).click();
      await expect(page.getByTestId('consequences')).toContainText('It can never move to another team.');
      await check(page, 'hand over');
      await shot(page, 'hand-over');
      await page.getByRole('button', { name: 'Hand over', exact: true }).click();
      await expect(page.getByTestId('access')).toContainText('Everybody who may connect in the team payments can connect.');
      await expect(page.getByRole('button', { name: 'Connect' })).toBeVisible();
      await expect(page.locator('.mantine-Notification-root')).toHaveCount(0, { timeout: 10_000 });
      await check(page, 'cluster of the team');
      await shot(page, 'cluster-of-team');
    });

    test('a lead gives a cluster to a robot and manages robots', async ({ page }) => {
      await visit(page, '/?mockRole=lead');
      await visit(page, '/clusters/payments-integration-environment-eu');
      await check(page, 'cluster of a member');
      await shot(page, 'cluster-lead');
      await page.getByRole('button', { name: 'Change owner' }).click();
      await page.getByRole('radio', { name: 'A robot of the team' }).click();
      await page.getByRole('combobox', { name: 'Robot' }).click();
      await page.getByRole('option', { name: 'ci' }).click();
      await check(page, 'change owner');
      await shot(page, 'change-owner-lead');
      await page.getByRole('dialog').getByRole('button', { name: 'Change owner' }).click();
      await expect(page.getByTestId('access')).toContainText('The robot ci');
      await expect(page.locator('.mantine-Notification-root')).toHaveCount(0, { timeout: 10_000 });
      await nav(page, 'Robots');
      await expect(page.getByTestId('robot')).toHaveCount(1);
      await check(page, 'robots');
      await shot(page, 'robots');
      await page.getByRole('button', { name: 'Create robot' }).click();
      await page.getByRole('textbox', { name: /^Name/ }).fill('nightly');
      await check(page, 'create robot');
      await shot(page, 'robot-form');
      await page.getByRole('button', { name: 'Create', exact: true }).click();
      await page.getByRole('button', { name: 'Create token for nightly' }).click();
      await page.getByRole('textbox', { name: /^Name/ }).fill('job');
      await check(page, 'robot token');
      await shot(page, 'robot-token-form');
      await page.getByRole('button', { name: 'Cancel' }).click();
      await page.getByRole('button', { name: 'Delete ci' }).click();
      await check(page, 'delete robot');
      await shot(page, 'robot-delete');
    });

    test('an administrator ends the access of a person and hands over the clusters', async ({ page }) => {
      await visit(page, '/');
      await nav(page, 'People');
      await expect(page.getByTestId('person-row')).toHaveCount(5);
      await check(page, 'people');
      await shot(page, 'people');
      await page.getByRole('link', { name: 'sam@example.com' }).click();
      await expect(page.getByTestId('owned-cluster')).toHaveCount(1);
      await check(page, 'person');
      await shot(page, 'person');
      await page.getByRole('button', { name: 'End access' }).click();
      await check(page, 'end access');
      await shot(page, 'end-access');
      await page.getByRole('dialog').getByRole('button', { name: 'End access' }).click();
      await expect(page.getByTestId('access-left')).toContainText('No browser session');
      await page.getByRole('button', { name: /^Change owner of/ }).click();
      await page.getByRole('radio', { name: 'Another person' }).click();
      await page.getByRole('textbox', { name: /^Person/ }).fill('kim@example.com');
      await check(page, 'change owner as an administrator');
      await shot(page, 'change-owner-admin');
      await page.getByRole('dialog').getByRole('button', { name: 'Change owner' }).click();
      await expect(page.getByText('This person owns no cluster.')).toBeVisible();
      await expect(page.locator('.mantine-Notification-root')).toHaveCount(0, { timeout: 10_000 });
      await page.getByRole('button', { name: 'Release name' }).click();
      await check(page, 'release name');
      await shot(page, 'release-name');
      await page.getByRole('dialog').getByRole('button', { name: 'Release name' }).click();
      await expect(page.getByTestId('account')).toContainText('No account holds this name.');
      await shot(page, 'person-released');
    });

    test('local accounts: first sign-in, adding a person and the own password', async ({ page, consoleGuard }) => {
      consoleGuard.allow(/status of (400|401|403|404)/);
      await visit(page, '/?mockRole=both');
      await expect(page.getByRole('link', { name: 'Sign in with single sign-on' })).toBeVisible();
      await check(page, 'sign-in with both');
      await shot(page, 'signin-both');
      await visit(page, '/people?mockRole=local');
      await expect(page.getByRole('link', { name: 'Sign in with single sign-on' })).toHaveCount(0);
      const name = page.getByRole('textbox', { name: /^Name/ });
      const password = page.getByLabel(/^Password/);
      await name.fill('noor@example.com');
      await password.fill('wrong');
      await page.getByRole('button', { name: 'Sign in' }).click();
      await expect(page.getByRole('alert')).toContainText('The name or the password is wrong, or sign-in is blocked for now.');
      await check(page, 'local sign-in');
      await shot(page, 'signin-local');
      await page.evaluate(() => {
        const key = 'fastcluster-mock-state';
        const saved = JSON.parse(window.sessionStorage.getItem(key) ?? '{}') as { local: Record<string, object> };
        Object.assign(saved.local['noor@example.com'] ?? {}, { mustChangePassword: true });
        window.sessionStorage.setItem(key, JSON.stringify(saved));
      });
      await visit(page, '/people');
      await name.fill('noor@example.com');
      await password.fill('three quiet wooden boats');
      await password.press('Enter');
      const next = page.getByRole('textbox', { name: 'New password', exact: true });
      await expect(next).toBeFocused();
      await next.fill('seven green lamps');
      await page.getByRole('textbox', { name: 'New password again' }).fill('seven green lamps');
      await check(page, 'new password');
      await shot(page, 'signin-new-password');
      // Signed in, the page loads again; the mock takes its role from here.
      await page.evaluate(() => window.sessionStorage.setItem('fastcluster-mock-role', 'admin'));
      await page.getByRole('button', { name: 'Change password and sign in' }).click();
      await page.getByRole('button', { name: 'Add person' }).click();
      const dialog = page.getByRole('dialog');
      await dialog.getByRole('textbox', { name: /^Name/ }).fill('ira');
      await dialog.getByRole('combobox', { name: /^Groups/ }).fill('payments');
      await page.getByRole('option', { name: 'payments-developers' }).click();
      await page.keyboard.press('Escape');
      await check(page, 'add person');
      await shot(page, 'person-add');
      await dialog.getByRole('button', { name: 'Add person' }).click();
      await expect(page.getByTestId('one-time-password')).toBeVisible();
      await check(page, 'one-time password');
      await shot(page, 'person-one-time-password');
      await page.getByRole('button', { name: 'Done' }).click();
      await check(page, 'people with local accounts');
      await shot(page, 'people-local');
      await page.getByRole('link', { name: 'noor@example.com' }).click();
      await expect(page.getByTestId('local-account')).toBeVisible();
      await check(page, 'person with a local account');
      await shot(page, 'person-local');
      await page.getByRole('button', { name: 'Reset password' }).click();
      await check(page, 'reset password');
      await shot(page, 'person-reset');
      await page.getByRole('button', { name: 'Cancel' }).click();
      await page.getByRole('button', { name: 'Disable' }).click();
      await check(page, 'disable');
      await shot(page, 'person-disable');
      await visit(page, '/about');
      await page.getByRole('button', { name: 'Change password' }).click();
      await check(page, 'change password');
      await shot(page, 'password-change');
    });

    test('a blocked sign-in is unlocked by an administrator and by a lead', async ({ page }) => {
      if ((page.viewportSize()?.width ?? 0) < 500) await page.setViewportSize({ width: 360, height: 800 });
      await visit(page, '/people?mockRole=admin&mockScene=blocked');
      await expect(page.getByText('Sign-in blocked')).toBeVisible();
      await check(page, 'people with a blocked sign-in');
      await shot(page, 'people-blocked');
      await page.getByRole('link', { name: 'noor@example.com' }).click();
      await expect(page.getByTestId('sign-in-blocked')).toBeVisible();
      await check(page, 'person with a blocked sign-in');
      await shot(page, 'person-blocked');
      await page.getByRole('button', { name: 'Unlock noor@example.com' }).click();
      await expect(page.getByTestId('sign-in-blocked')).toHaveCount(0);
      await visit(page, '/usage?scope=team%3Apayments&mockRole=lead&mockScene=blocked');
      await expect(page.getByTestId('blocked-person')).toBeVisible();
      await check(page, 'team with a blocked sign-in');
      await shot(page, 'team-blocked');
      await page.getByRole('button', { name: 'Unlock noor@example.com' }).click();
      await expect(page.getByTestId('blocked-person')).toHaveCount(0);
    });

    test('an administrator frees a reserved name', async ({ page }) => {
      if ((page.viewportSize()?.width ?? 0) < 500) await page.setViewportSize({ width: 360, height: 800 });
      await visit(page, '/');
      await nav(page, 'Reserved names');
      await expect(page.locator('html')).toHaveAttribute('data-mantine-color-scheme', theme);
      await expect(page.getByTestId('name-row')).toHaveCount(3);
      await check(page, 'reserved names');
      await shot(page, 'names');
      await page.getByRole('button', { name: 'Free preview-1042' }).click();
      await check(page, 'free a name');
      await shot(page, 'name-free');
      await page.getByRole('dialog').getByRole('button', { name: 'Free name' }).click();
      await expect(page.getByTestId('name-row')).toHaveCount(2);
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
      await page.getByRole('link', { name: 'and 32 more: Not in order' }).click();
      await expect(page.getByRole('heading', { name: 'Not in order' })).toBeVisible();
      await check(page, 'long list');
      await shot(page, 'usage-disorder');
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
      await expect(page.getByText(/Ask your administrator for the developer role/)).toBeVisible();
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
      await visit(page, '/?loginError=name_taken');
      await check(page, 'name taken');
      await shot(page, 'signin-name-taken');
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
  for (const url of ['/', '/new', '/clusters/demo', '/clusters/payments-integration-environment-eu', '/overview', '/usage', '/usage?scope=team%3Apayments', '/usage?scope=all', '/tokens', '/login', '/robots', '/people', '/people/sam%40example.com', '/names', '/audit', '/about']) {
    await visit(page, url);
    await check(page, `360 ${url}`);
  }
  await visit(page, '/login');
  await page.getByRole('textbox', { name: /^Code/ }).fill('BCDFGHJK');
  await page.getByRole('button', { name: 'Continue' }).click();
  await expect(page.getByRole('button', { name: 'Confirm sign-in' })).toBeInViewport();
  await check(page, '360 login details');
  await otherAddress(page);
  await check(page, '360 login elsewhere');
  await shot(page, 'login-elsewhere');
  await expect(page.locator('html')).toHaveAttribute('data-mantine-color-scheme', 'dark');
  await page.getByRole('button', { name: /light|dark|theme|scheme/i }).first().click();
  await expect(page.locator('html')).toHaveAttribute('data-mantine-color-scheme', 'light');
  await page.reload();
  await expect(page.locator('html')).toHaveAttribute('data-mantine-color-scheme', 'light');
});
