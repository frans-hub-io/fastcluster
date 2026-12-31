// What a person does in the console, in Chrome. Usage: node browser.cjs PERSON STEP [ARGUMENT...]
// PLAYWRIGHT is the directory of playwright-core, PROFILES keeps the cookies of each person, CONSOLE and PROXY are addresses.
const fs = require('node:fs');
const path = require('node:path');
const { chromium } = require(process.env.PLAYWRIGHT);

const [who, step, ...args] = process.argv.slice(2);
const { CONSOLE, PROXY, PROFILES } = process.env;
const button = (scope, name) => scope.getByRole('button', { name, exact: true });

async function has(locator, text) {
  await locator.filter({ hasText: text }).first().waitFor();
}

const steps = {
  async 'sign-in'(page, password) {
    await page.goto(CONSOLE);
    await page.getByRole('link', { name: 'Sign in with single sign-on' }).click();
    await page.locator('input[name=login]').fill(`${who}@example.com`);
    await page.locator('input[name=password]').fill(password);
    await page.locator('button[type=submit]').click();
    await page.getByRole('heading', { level: 1, name: 'Clusters' }).waitFor();
  },
  async 'no-sign-in'(page, password) {
    await page.goto(CONSOLE);
    await page.getByRole('link', { name: 'Sign in with single sign-on' }).click();
    await page.locator('input[name=login]').fill(`${who}@example.com`);
    await page.locator('input[name=password]').fill(password);
    await page.locator('button[type=submit]').click();
    await has(page.locator('body'), /invalid/i);
  },
  async 'signed-out'(page) {
    await page.goto(`${CONSOLE}/`);
    await page.getByRole('link', { name: 'Sign in with single sign-on' }).waitFor();
  },
  async create(page, name, profile, team) {
    await page.goto(CONSOLE);
    await page.getByRole('link', { name: 'New cluster' }).first().click();
    await page.getByRole('combobox', { name: 'Team' }).click();
    await page.getByRole('option', { name: team, exact: true }).click();
    await page.getByTestId(`profile-${profile}`).click();
    await page.getByRole('textbox', { name: /^Name/ }).fill(name);
    await button(page, 'Create cluster').click();
    await page.getByRole('heading', { level: 1, name }).waitFor();
  },
  async ready(page, name) {
    await page.goto(`${CONSOLE}/clusters/${name}`);
    await has(page.getByTestId('phase'), 'Ready');
    await has(page.getByTestId('network'), 'Applications can have a web address.');
  },
  async confirm(page, code) {
    await page.goto(`${CONSOLE}/login`);
    await page.getByRole('textbox', { name: /^Code/ }).fill(code);
    await button(page, 'Continue').click();
    await button(page, 'Confirm sign-in').click();
    await page.getByText('The program is signed in').waitFor();
  },
  async open(page, name, hostname, text) {
    await page.goto(`${CONSOLE}/clusters/${name}`);
    const link = page.getByTestId('application').getByRole('link', { name: hostname });
    const [application] = await Promise.all([page.waitForEvent('popup', { timeout: 180_000 }), link.click({ timeout: 180_000 })]);
    const shown = async () => (await application.locator('body').innerText().catch((e) => e.message)).trim().slice(0, 200);
    const first = await shown();
    let last = first;
    let reloads = 0;
    // The Gateway may need a moment for a new address. A person loads the page again.
    for (; !last.includes(text) && reloads < 30; reloads += 1) {
      await application.waitForTimeout(1000);
      await application.reload().catch(() => {});
      last = await shown();
    }
    console.log(`${application.url()} after ${reloads} reloads, at first: ${first}`);
    if (!last.includes(text)) throw new Error(`the application shows: ${last}`);
  },
  async 'hand-over'(page, name, team) {
    await page.goto(`${CONSOLE}/clusters/${name}`);
    await button(page, 'Hand over to the team').click();
    await button(page.getByRole('dialog'), 'Hand over').click();
    await has(page.getByTestId('access'), `Everybody who may connect in the team ${team} can connect.`);
  },
  async token(page, name, ...permissions) {
    await page.goto(`${CONSOLE}/tokens`);
    await button(page, 'Create token').click();
    await tokenForm(page, name, permissions);
  },
  async robot(page, team, name, ...permissions) {
    await page.goto(`${CONSOLE}/robots`);
    await button(page, 'Create robot').click();
    await page.getByRole('combobox', { name: 'Team' }).click();
    await page.getByRole('option', { name: team, exact: true }).click();
    await page.getByRole('textbox', { name: /^Name/ }).fill(name);
    await button(page, 'Create').click();
    await button(page, `Create token for ${name}`).click();
    await tokenForm(page, 'job', permissions);
  },
  async 'ends-soon'(page, name, text) {
    await page.goto(`${CONSOLE}/clusters/${name}`);
    await page.getByTestId('ends-soon').filter({ hasText: text }).waitFor({ timeout: 300_000 });
    console.log(await page.getByTestId('ends-soon').innerText());
  },
  async gone(page, name) {
    await page.goto(`${CONSOLE}/clusters/${name}`);
    await page.getByText('There is no such cluster').waitFor();
  },
  async leaves(page, person, cluster, heir) {
    await page.goto(`${CONSOLE}/people`);
    await page.getByRole('link', { name: person }).click();
    await button(page, 'End access').click();
    await button(page.getByRole('dialog'), 'End access').click();
    await has(page.getByTestId('access-left'), 'No browser session');
    await button(page, `Change owner of ${cluster}`).click();
    await page.getByRole('radio', { name: 'Another person' }).click();
    await page.getByRole('textbox', { name: /^Person/ }).fill(heir);
    await button(page.getByRole('dialog'), 'Change owner').click();
    await page.getByText('This person owns no cluster.').waitFor();
  },
};

/** Prints only the value of the token. */
async function tokenForm(page, name, permissions) {
  const dialog = page.getByRole('dialog');
  await dialog.getByRole('textbox', { name: /^Name/ }).fill(name);
  for (const permission of permissions) await dialog.getByRole('checkbox', { name: permission }).check();
  await button(dialog, 'Create').click();
  process.stdout.write(await page.getByTestId('token-value').innerText());
  await button(page, 'I have stored it').click();
}

(async () => {
  const browser = await chromium.launch({
    channel: process.env.BROWSER_CHANNEL || undefined,
    executablePath: process.env.BROWSER || undefined,
    proxy: PROXY ? { server: PROXY } : undefined,
  });
  const file = path.join(PROFILES, `${who}.json`);
  const context = await browser.newContext({
    storageState: fs.existsSync(file) ? file : undefined,
    ignoreHTTPSErrors: true,
    viewport: { width: 1280, height: 900 },
  });
  context.setDefaultTimeout(60_000);
  const page = await context.newPage();
  try {
    await steps[step](page, ...args);
  } catch (e) {
    console.error(`${who} ${step}: ${e.message}`);
    console.error(page.url());
    console.error((await page.locator('body').innerText().catch(() => '')).slice(0, 3000).replace(/fc_\S+/g, 'fc_...'));
    process.exitCode = 1;
  } finally {
    await context.storageState({ path: file });
    await browser.close();
  }
})();
