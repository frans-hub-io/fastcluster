import { act, cleanup, screen, waitFor, within } from '@testing-library/react';
import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { loadPage } from '../lib/navigate';
import { returnPath } from '../lib/password';
import { calls, MOCK_CODE, MOCK_ONE_TIME, MOCK_PASSWORD, MOCK_TOKEN_VALUE, state } from '../mocks/handlers';
import { infoFor, NAMES, SCOPES } from '../mocks/fixtures';
import { server } from '../mocks/node';
import { renderApp } from '../test/render';

vi.mock('../lib/navigate', () => ({ loadPage: vi.fn() }));

const rows = (id: string) => screen.queryAllByTestId(id);
const storageDump = () => JSON.stringify([window.localStorage, window.sessionStorage].map((s) => Object.keys(s).map((k) => [k, s.getItem(k)])));

/** The list is there. The same cluster can also be under what needs attention. */
const listed = (name: string) => waitFor(() => expect(rows('cluster-row').some((row) => within(row).queryByRole('link', { name }))).toBe(true));

type User = ReturnType<typeof renderApp>['user'];

async function choose(user: User, label: string, option: string) {
  await user.click(await screen.findByRole('combobox', { name: label }));
  await user.click(await screen.findByRole('option', { name: option, hidden: true }));
}

describe('clusters', () => {
  it('searches by name and turns pages', async () => {
    const [demo] = state.clusters;
    if (demo) state.clusters = Array.from({ length: 60 }, (_, i) => ({ ...demo, name: `web-${String(i).padStart(2, '0')}` }));
    const { user } = renderApp('/');
    await listed('web-00');
    expect(rows('cluster-row')).toHaveLength(25);
    await user.click(screen.getByRole('button', { name: 'Next' }));
    await user.click(screen.getByRole('button', { name: 'Next' }));
    expect(screen.getByTestId('page-range')).toHaveTextContent('51–60 of 60');
    expect(rows('cluster-row')).toHaveLength(10);
    expect(screen.getByRole('button', { name: 'Next' })).toBeDisabled();
    await user.type(screen.getByRole('textbox', { name: 'Search by name' }), 'WEB-0');
    expect(rows('cluster-row')).toHaveLength(10);
    expect(rows('cluster-row')[0]).toHaveTextContent('web-00');
    expect(screen.queryByTestId('page-range')).not.toBeInTheDocument();
  });

  it('says which clusters end because nobody uses them', async () => {
    renderApp('/');
    const row = (name: string) => rows('cluster-row').find((r) => r.textContent.includes(name));
    await listed('demo');
    expect(row('demo')).toHaveTextContent('if unused');
    expect(row('ranking')).not.toHaveTextContent('if unused');
  });

  it('says that the list may be out of date', async () => {
    renderApp('/');
    await listed('demo');
    expect(screen.queryByText('These clusters may be out of date')).not.toBeInTheDocument();
    cleanup();
    state.staleSince = new Date(Date.now() - 5 * 60_000).toISOString();
    renderApp('/');
    expect(await screen.findByText(/what it knew 5 min/)).toBeInTheDocument();
  });

  it('tells everybody on every page that the end of clusters is rehearsed', async () => {
    renderApp('/');
    await listed('demo');
    expect(screen.queryByTestId('rehearsal')).not.toBeInTheDocument();
    for (const path of ['/', '/about', '/clusters/demo']) {
      cleanup();
      server.use(http.get('/api/v1/info', () => HttpResponse.json({ ...infoFor('viewer'), lifetimeHourMinutes: 1 })));
      renderApp(path);
      expect(await screen.findByTestId('rehearsal')).toHaveTextContent('An hour of every lifetime lasts 1 min.');
    }
  });

  it('lists all clusters for an administrator and narrows to their own', async () => {
    const { user } = renderApp('/');
    await listed('demo');
    expect(rows('cluster-row')).toHaveLength(4);
    await user.click(screen.getByText('Mine (1)'));
    expect(rows('cluster-row')).toHaveLength(1);
  });

  it('filters by team and clears the filters', async () => {
    const { user } = renderApp('/');
    await user.click(await screen.findByRole('combobox', { name: 'Team' }));
    await user.click(await screen.findByRole('option', { name: 'search', hidden: true }));
    expect(rows('cluster-row')).toHaveLength(1);
    await user.click(screen.getByRole('combobox', { name: 'State' }));
    await user.click(await screen.findByRole('option', { name: 'Blocked', hidden: true }));
    expect(screen.getByText('No cluster matches')).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: 'Clear filters' }));
    expect(rows('cluster-row')).toHaveLength(4);
  });

  it('shows a viewer no create action, and says why on the create page', async () => {
    state.role = 'viewer';
    renderApp('/');
    expect(await screen.findByText(/Ask your administrator for the developer role/)).toBeInTheDocument();
    expect(screen.queryByRole('link', { name: /New cluster/ })).not.toBeInTheDocument();
    expect(screen.queryByRole('link', { name: 'Audit' })).not.toBeInTheDocument();
  });

  it('refuses the create page to a viewer', async () => {
    state.role = 'viewer';
    renderApp('/new');
    expect(await screen.findByText('You cannot create clusters')).toBeInTheDocument();
  });

  it('shows the empty state', async () => {
    state.clusters = [];
    renderApp('/');
    expect(await screen.findByText('No clusters')).toBeInTheDocument();
  });

  it('shows a failed load with retry', async () => {
    server.use(http.get('/api/v1/clusters', () => HttpResponse.json({ code: 'internal', message: 'it broke' }, { status: 500 })));
    renderApp('/');
    expect(await screen.findByText('it broke', {}, { timeout: 15_000 })).toBeInTheDocument();
  });

  it('renders text from the cluster as text', async () => {
    renderApp('/clusters/payments-integration-environment-eu');
    expect(await screen.findByText(/<b>Text stays text\.<\/b>/)).toBeInTheDocument();
    expect(document.querySelector('b')?.textContent).not.toBe('Text stays text.');
  });
});

describe('start page', () => {
  it('puts what needs attention first, the worst before the rest, and says who acts', async () => {
    renderApp('/');
    const items = await screen.findAllByTestId('attention-row');
    expect(items[0]).toHaveTextContent(/payments-integration-environment-eu.*The cluster cannot start.*Who acts: Its owner/);
    expect(items[1]).toHaveTextContent(/demo.*Ends in .*nobody uses it.*The host refuses fields of objects.*Who acts: You/);
    expect(items).toHaveLength(2);
  });

  it('keeps a cluster from there', async () => {
    const { user } = renderApp('/');
    await user.click(await screen.findByRole('button', { name: 'Keep demo' }));
    await waitFor(() => expect(calls.some((c) => c.method === 'POST' && c.path === '/api/v1/clusters/demo/keep')).toBe(true));
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Keep demo' })).not.toBeInTheDocument());
  });

  it('shows no attention for clusters in order, and who is asked about the rest', async () => {
    state.role = 'lead';
    state.clusters = state.clusters.filter((c) => c.name === 'checkout-tests');
    renderApp('/');
    await listed('checkout-tests');
    expect(screen.queryByTestId('attention')).not.toBeInTheDocument();
    cleanup();
    state.clusters = state.clusters.map((c) => ({ ...c, used: { ...c.used, storage: '9500Mi' }, conditions: [{ type: 'SyncPaused', status: 'True', reason: 'DatabaseUnknown', message: '', lastTransitionTime: null }] }));
    renderApp('/');
    const row = await screen.findByTestId('attention-row');
    expect(row).toHaveTextContent('Who acts: Your administrator.');
    expect(row).toHaveTextContent('Nearly full: 92.7 % storage.');
    expect(within(screen.getByTestId('cluster-row')).getByText('Not working')).toBeInTheDocument();
  });

  it('shows what is left for the person and each team', async () => {
    state.role = 'developer';
    renderApp('/');
    const left = await screen.findByTestId('quota-left');
    expect(left).toHaveTextContent('3 of 3 left');
    await waitFor(() => expect(left).toHaveTextContent('Team payments 4 clusters, 10 CPU, 20Gi memory and 20Gi storage left'));
    expect(left).not.toHaveTextContent('search');
    cleanup();
    state.role = 'viewer';
    renderApp('/');
    await screen.findByText('No clusters');
    expect(screen.queryByTestId('quota-left')).not.toBeInTheDocument();
  });

  it('keeps the filters in the address', async () => {
    const { user } = renderApp('/?team=payments&state=Ready');
    await listed('checkout-tests');
    expect(rows('cluster-row')).toHaveLength(1);
    expect(screen.queryByTestId('attention')).not.toBeInTheDocument();
    await user.click(screen.getByRole('combobox', { name: 'Profile' }));
    await user.click(await screen.findByRole('option', { name: 'small', hidden: true }));
    expect(new URLSearchParams(window.location.search).get('profile')).toBe('small');
    expect(new URLSearchParams(window.location.search).get('team')).toBe('payments');
    cleanup();
    renderApp('/?owner=nobody%40example.com');
    await user.click(await screen.findByRole('button', { name: 'Clear filters' }));
    expect(window.location.search).toBe('');
    expect(rows('cluster-row')).toHaveLength(4);
  });

  it('copies the command and the endpoint without opening the cluster', async () => {
    const { user } = renderApp('/');
    await listed('demo');
    await user.click(screen.getByRole('button', { name: 'Actions of demo' }));
    await user.click(await screen.findByRole('menuitem', { name: 'Copy kubeconfig command' }));
    expect(await window.navigator.clipboard.readText()).toBe('fastcluster kubeconfig demo');
    cleanup();
    renderApp('/');
    await listed('demo');
    await user.click(screen.getByRole('button', { name: 'Actions of demo' }));
    await user.click(await screen.findByRole('menuitem', { name: 'Copy API endpoint' }));
    expect(await window.navigator.clipboard.readText()).toBe('https://demo.clusters.example.com:6443');
    cleanup();
    renderApp('/');
    await listed('demo');
    await user.click(screen.getByRole('button', { name: 'Actions of ranking' }));
    await screen.findByRole('menuitem', { name: 'Copy API endpoint' });
    expect(screen.queryByRole('menuitem', { name: /Connect|kubeconfig/ })).not.toBeInTheDocument();
  });

  it('creates another cluster with the same settings', async () => {
    const { user } = renderApp('/');
    await listed('ranking');
    const large = state.clusters.find((c) => c.name === 'checkout-tests');
    if (large) Object.assign(large, { profile: 'large' });
    await user.click(screen.getByRole('button', { name: 'Actions of ranking' }));
    await user.click(await screen.findByRole('menuitem', { name: 'Create another like this' }));
    expect(await screen.findByTestId('like')).toHaveTextContent('The settings of ranking are chosen. Its data and its applications are not copied.');
    expect(screen.getByRole('combobox', { name: 'Team' })).toHaveValue('search');
    await user.type(screen.getByRole('textbox', { name: /^Name/ }), 'ranking-2');
    await user.click(screen.getByRole('button', { name: 'Create cluster' }));
    await screen.findByRole('heading', { level: 1, name: 'ranking-2' });
    expect(calls.find((c) => c.method === 'POST')?.body).toMatchObject({ name: 'ranking-2', profile: 'small', team: 'search' });
  });

  it('takes nothing over that the person may not choose', async () => {
    state.role = 'developer';
    renderApp('/new?like=old&profile=gone&team=search');
    const note = await screen.findByTestId('like');
    expect(note).toHaveTextContent('Its profile is not offered any more');
    expect(note).toHaveTextContent('You may not create clusters in the team search');
    expect(screen.getByRole('combobox', { name: 'Team' })).toHaveValue('');
    expect(screen.getByTestId('profile-small')).toBeChecked();
  });
});

describe('new cluster', () => {
  it('says how long the profile lets it live, validates and creates', async () => {
    const { user } = renderApp('/new');
    expect(await screen.findByTestId('lifetime')).toHaveTextContent('The cluster is deleted 7d after it is created, or earlier when nobody uses it for 1d. Its volumes and all data are deleted with it.');
    const submit = screen.getByRole('button', { name: 'Create cluster' });
    expect(submit).toBeDisabled();
    await choose(user, 'Team', 'No team');
    await user.type(screen.getByRole('textbox', { name: /^Name/ }), 'Bad_Name');
    expect(screen.getByText(/1 to 40 lowercase letters/)).toBeInTheDocument();
    await user.clear(screen.getByRole('textbox', { name: /^Name/ }));
    await user.type(screen.getByRole('textbox', { name: /^Name/ }), 'web-preview');
    await user.click(submit);
    expect(await screen.findByRole('heading', { level: 1, name: 'web-preview' })).toBeInTheDocument();
    const post = calls.find((c) => c.method === 'POST' && c.path === '/api/v1/clusters');
    expect(post?.body).toEqual({ name: 'web-preview', profile: 'small', kubernetesVersion: '1.37' });
    expect(post?.csrf).toBe('1');
  });

  it('disables a profile that does not fit and says why', async () => {
    state.role = 'admin';
    state.clusters = state.clusters.slice(0, 2).map((c) => ({ ...c, owner: 'alex@example.com' }));
    renderApp('/new');
    const large = await screen.findByTestId('profile-large');
    expect(large).toBeDisabled();
    expect(within(large).getByText(/Needs 8 CPU; 2 left/)).toBeInTheDocument();
  });

  it('names the team limit that refuses and sends the chosen team', async () => {
    state.role = 'developer';
    const { user } = renderApp('/new');
    expect(await screen.findByTestId('profile-large')).toBeEnabled();
    await user.click(screen.getByRole('combobox', { name: 'Team' }));
    await user.click(await screen.findByRole('option', { name: 'payments', hidden: true }));
    const large = screen.getByTestId('profile-large');
    expect(large).toBeDisabled();
    expect(within(large).getByText(/Needs 50Gi storage; the team payments has 20Gi left/)).toBeInTheDocument();
    const team = screen.getByRole('table', { name: 'Remaining budget of payments' });
    expect(within(team).getByRole('row', { name: /^Storage/ })).toHaveTextContent('20Gi10Gi');
    await user.type(screen.getByRole('textbox', { name: /^Name/ }), 'web-preview');
    await user.click(screen.getByRole('button', { name: 'Create cluster' }));
    await screen.findByRole('heading', { level: 1, name: 'web-preview' });
    expect(calls.find((c) => c.method === 'POST')?.body).toMatchObject({ team: 'payments' });
  });

  it('creates a cluster for the team, past the own limit', async () => {
    state.role = 'developer';
    const [demo] = state.clusters;
    if (demo) state.clusters.push(...['a', 'b', 'c'].map((name) => ({ ...demo, name, owner: 'dana@example.com' })));
    const { user } = renderApp('/new');
    await choose(user, 'Team', 'payments');
    await user.type(screen.getByRole('textbox', { name: /^Name/ }), 'web-preview');
    expect(screen.getByRole('button', { name: 'Create cluster' })).toBeDisabled();
    await user.click(screen.getByRole('radio', { name: 'The team' }));
    expect(screen.queryByRole('table', { name: 'Your remaining budget' })).not.toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: 'Create cluster' }));
    await screen.findByRole('heading', { level: 1, name: 'web-preview' });
    expect(calls.find((c) => c.method === 'POST')?.body).toMatchObject({ team: 'payments', owner: { kind: 'Team' } });
  });

  it('asks for the team and has no silent default', async () => {
    const { user } = renderApp('/new');
    await user.type(await screen.findByRole('textbox', { name: /^Name/ }), 'web-preview');
    const submit = screen.getByRole('button', { name: 'Create cluster' });
    expect(screen.getByRole('combobox', { name: 'Team' })).toHaveValue('');
    expect(submit).toBeDisabled();
    await choose(user, 'Team', 'No team');
    expect(submit).toBeEnabled();
    await user.clear(screen.getByRole('textbox', { name: /^Name/ }));
    await user.type(screen.getByRole('textbox', { name: /^Name/ }), 'web--preview');
    expect(screen.getByText(/two dashes in a row/)).toBeInTheDocument();
    expect(submit).toBeDisabled();
  });

  it('offers only teams when a team is required', async () => {
    state.requireTeam = true;
    const { user } = renderApp('/new');
    await user.click(await screen.findByRole('combobox', { name: 'Team' }));
    await screen.findByRole('option', { name: 'payments', hidden: true });
    expect(screen.queryByRole('option', { name: 'No team', hidden: true })).not.toBeInTheDocument();
  });

  it('says what network access each profile gives', async () => {
    const { user } = renderApp('/new');
    expect(await screen.findByTestId('profile-large')).toHaveTextContent('Pods reach only 2 address ranges outside the cluster, not the internet. Applications have no address outside the cluster.');
    expect(screen.getByTestId('network')).toHaveTextContent('Pods reach the internet, but no private network.Applications can have a web address. An HTTPRoute gives them one');
    expect(screen.queryByRole('list', { name: 'Open address ranges' })).not.toBeInTheDocument();
    expect(screen.getByText(/part of the address of every application/)).toBeInTheDocument();
    await user.click(screen.getByTestId('profile-large'));
    const open = within(screen.getByTestId('network')).getByRole('list', { name: 'Open address ranges' });
    expect(within(open).getAllByRole('listitem').map((li) => li.textContent)).toEqual(['198.51.100.0/24, TCP 5432, UDP 8000–8099', '2001:db8:85a3::/48, every port']);
    expect(screen.getByTestId('network')).toHaveTextContent('You reach them with kubectl port-forward.');
    expect(screen.queryByText(/part of the address of every application/)).not.toBeInTheDocument();
  });

  it('says what the Pods of this cluster reach', async () => {
    renderApp('/clusters/payments-integration-environment-eu');
    expect(await screen.findByTestId('network')).toHaveTextContent('Pods reach only 2 address ranges outside the cluster, not the internet.198.51.100.0/24, TCP 5432');
  });

  it('says when a reserved name is free', async () => {
    const message = 'this cluster name is not available before 2026-03-09 11:00 UTC, because it was in use a short time ago; choose another one';
    server.use(http.post('/api/v1/clusters', () => HttpResponse.json({ code: 'name_taken', message, details: { freeAt: '2026-03-09T11:00:00Z' } }, { status: 409 })));
    const { user } = renderApp('/new');
    await user.type(await screen.findByRole('textbox', { name: /^Name/ }), 'web-preview');
    await choose(user, 'Team', 'No team');
    await user.click(screen.getByRole('button', { name: 'Create cluster' }));
    expect(await screen.findByText(message)).toBeInTheDocument();
  });

  it('shows the server refusal', async () => {
    const { user } = renderApp('/new');
    await user.type(await screen.findByRole('textbox', { name: /^Name/ }), 'ranking');
    await choose(user, 'Team', 'No team');
    await user.click(screen.getByRole('button', { name: 'Create cluster' }));
    expect(await screen.findByText('this cluster name is not available')).toBeInTheDocument();
  });
});

describe('cluster in plain words', () => {
  it('says what is wrong, what to do and whom to ask', async () => {
    state.role = 'lead';
    const paused = { type: 'SyncPaused', status: 'True' as const, reason: 'DatabaseUnknown', message: 'words of <b>the host</b>', lastTransitionTime: null };
    state.clusters = state.clusters.map((c) => ({ ...c, conditions: [paused] }));
    renderApp('/clusters/checkout-tests');
    const health = await screen.findByTestId('health');
    expect(health).toHaveTextContent('Does not work as it should');
    expect(health).toHaveTextContent('new Pods do not start');
    expect(health).toHaveTextContent('Who acts: Your administrator');
    expect(health).toHaveTextContent('words of <b>the host</b>');
    await waitFor(() => expect(within(health).getByTestId('support')).toHaveTextContent('Platform team, chat channel #platform'));
    expect(screen.queryByTestId('condition-row')).not.toBeInTheDocument();
    expect(calls.some((c) => c.path.endsWith('/events'))).toBe(false);
  });

  it('keeps the raw conditions and events one click away', async () => {
    const { user } = renderApp('/clusters/demo');
    await user.click(await screen.findByText('Raw details: conditions and events'));
    expect(await screen.findAllByTestId('condition-row')).not.toHaveLength(0);
    expect((await screen.findAllByTestId('event-row'))[0]).toHaveTextContent('Expiring');
  });

  it('shows the life of the cluster, with names only for an auditor', async () => {
    const record = (action: string, principal: string, detail = {}) => ({ id: 90, at: new Date().toISOString(), principal, principalKind: 'user' as const, roles: '', action, cluster: 'checkout-tests', detail });
    state.audit.push(record('credential.issue', 'sam@example.com'), record('cluster.keep', NAMES.lead), record('cluster.owner', 'sam@example.com', { newOwner: NAMES.lead, newOwnerKind: 'User' }));
    renderApp('/clusters/checkout-tests');
    const all = await screen.findByRole('list', { name: 'Timeline' });
    expect(all).toHaveTextContent('Credential for kubectl issued by sam@example.com');
    expect(all).toHaveTextContent(`Given to ${NAMES.lead} by sam@example.com`);
    cleanup();
    state.role = 'lead';
    renderApp('/clusters/checkout-tests');
    const own = await screen.findByRole('list', { name: 'Timeline' });
    expect(own).toHaveTextContent('Kept by you');
    expect(own).toHaveTextContent('Given to another person by somebody else');
    expect(own).not.toHaveTextContent('Credential');
    expect(own).not.toHaveTextContent('sam@example.com');
  });

  it('opens the ways to connect from the address, and says who may in a pipeline', async () => {
    const { user } = renderApp('/clusters/demo?connect=1');
    await user.click(await screen.findByRole('radio', { name: 'Pipeline' }));
    expect(screen.getByTestId('connect-robot')).toHaveTextContent('a personal token of yours. A robot reaches only clusters that it owns itself, and this one is yours');
    cleanup();
    state.clusters = state.clusters.map((c) => (c.name === 'checkout-tests' ? { ...c, ownerKind: 'Robot' as const, owner: 'ci' } : c));
    state.role = 'lead';
    renderApp('/clusters/checkout-tests?connect=1');
    await user.click(await screen.findByRole('radio', { name: 'Pipeline' }));
    expect(screen.getByTestId('connect-robot')).toHaveTextContent('a token of the robot ci, which owns this cluster, or a personal token of a member of the team payments');
  });
});

describe('cluster', () => {
  it('shows only the actions the server allows', async () => {
    renderApp('/clusters/payments-integration-environment-eu');
    expect(await screen.findByRole('button', { name: /Delete/ })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Connect' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Keep' })).not.toBeInTheDocument();
    expect(screen.getByTestId('end')).toHaveTextContent('at its greatest age, 30d');
    expect(screen.queryByTestId('ends-soon')).not.toBeInTheDocument();
  });

  it('explains in two steps how to connect and gives a file without a secret', async () => {
    const create = vi.fn(() => 'blob:mock');
    URL.createObjectURL = create;
    URL.revokeObjectURL = () => undefined;
    const { user } = renderApp('/clusters/demo');
    await user.click(await screen.findByRole('button', { name: 'Connect' }));
    const dialog = screen.getByRole('dialog', { name: 'Connect to demo' });
    expect(within(dialog).getByTestId('login-command')).toHaveTextContent(`fastcluster login --console ${window.location.origin}`);
    const ready = await within(dialog).findByTestId('kubeconfig-ready');
    expect(ready).toHaveTextContent('The file holds no secret.');
    expect(within(ready).getByTestId('add-commands')).toHaveTextContent('fastcluster kubeconfig demo kubectl get pods --all-namespaces');
    expect(within(ready).getByTestId('kubeconfig-commands')).toHaveTextContent('export KUBECONFIG=~/Downloads/demo.kubeconfig.yaml kubectl get pods --all-namespaces');
    await user.click(within(ready).getByRole('radio', { name: 'Windows' }));
    expect(within(ready).getByTestId('kubeconfig-commands')).toHaveTextContent('$env:KUBECONFIG = "$HOME\\Downloads\\demo.kubeconfig.yaml" kubectl get pods --all-namespaces');
    await user.click(within(ready).getByRole('button', { name: 'Download file' }));
    expect(create).toHaveBeenCalledOnce();
    await user.click(within(dialog).getByRole('radio', { name: 'Pipeline' }));
    expect(within(dialog).getByTestId('pipeline-commands')).toHaveTextContent(`export FC_CONSOLE=${window.location.origin} fastcluster kubeconfig demo kubectl get pods`);
    expect(within(dialog).getByRole('link', { name: 'Open Robots' })).toHaveAttribute('href', '/robots');
    await user.click(within(dialog).getByRole('radio', { name: 'Agent' }));
    expect(within(dialog).getByTestId('mcp-config')).toHaveTextContent(`${window.location.origin}/mcp`);
    expect(within(dialog).getByTestId('mcp-config')).not.toHaveTextContent(MOCK_TOKEN_VALUE);
    expect(calls.filter((c) => c.path.includes('/credential'))).toEqual([]);
  });

  it('says when the kubeconfig is not ready, and whom a developer asks for a robot', async () => {
    state.role = 'developer';
    state.clusters = state.clusters.map((c) => ({ ...c, owner: 'dana@example.com', phase: 'Provisioning' as const }));
    state.transitionMs = 1e9;
    const { user } = renderApp('/clusters/demo');
    await user.click(await screen.findByRole('button', { name: 'Connect' }));
    expect(await screen.findByText(/the kubeconfig is not ready/)).toBeInTheDocument();
    await user.click(screen.getByRole('radio', { name: 'Pipeline' }));
    expect(screen.getByRole('dialog')).toHaveTextContent('a lead of your team creates a robot and its token');
    expect(screen.queryByRole('link', { name: 'Open Robots' })).not.toBeInTheDocument();
  });

  it('keeps an unused cluster and deletes with a typed name', async () => {
    const { user } = renderApp('/clusters/demo');
    expect(await screen.findByTestId('ends-soon')).toHaveTextContent('Nobody uses this cluster. Keep it, or connect to it, and it stays.');
    expect(screen.getByTestId('end')).toHaveTextContent('when nobody uses it for 1d');
    await user.click(screen.getByRole('button', { name: 'Keep' }));
    expect(await screen.findByText('Recorded that you still need this cluster.')).toBeInTheDocument();
    expect(screen.queryByTestId('ends-soon')).not.toBeInTheDocument();
    expect(calls.some((c) => c.method === 'POST' && c.path === '/api/v1/clusters/demo/keep')).toBe(true);

    state.transitionMs = 100;
    await user.click(screen.getByRole('button', { name: 'Delete' }));
    const dialog = screen.getByRole('dialog');
    expect(within(dialog).getByText('The data is deleted too')).toBeInTheDocument();
    expect(within(dialog).queryByText('This is not your cluster')).not.toBeInTheDocument();
    const confirm = within(dialog).getByRole('button', { name: 'Delete cluster' });
    await user.type(within(dialog).getByRole('textbox'), 'dem');
    expect(confirm).toBeDisabled();
    await user.type(within(dialog).getByRole('textbox'), 'o');
    await user.click(confirm);
    expect(await screen.findByText('demo is deleted', {}, { timeout: 12_000 })).toBeInTheDocument();
  });

  it('offers no way around the greatest age, and none to a person who may not keep', async () => {
    state.clusters = state.clusters.map((c) => (c.name === 'ranking' ? { ...c, idleTimeout: null, expiring: true } : c));
    renderApp('/clusters/ranking');
    expect(await screen.findByTestId('ends-soon')).toHaveTextContent('Nothing moves this end');
    expect(screen.queryByRole('button', { name: 'Keep' })).not.toBeInTheDocument();
    cleanup();
    state.role = 'viewer';
    state.clusters = state.clusters.map((c) => (c.name === 'demo' ? { ...c, owner: NAMES.viewer } : c));
    renderApp('/clusters/demo');
    expect(await screen.findByTestId('ends-soon')).toHaveTextContent('when somebody who may use it keeps it');
    expect(screen.queryByRole('button', { name: 'Keep' })).not.toBeInTheDocument();
  });

  it('names the owner and the team of a foreign cluster, and says that it keeps its volumes', async () => {
    const { user } = renderApp('/clusters/payments-integration-environment-eu');
    await user.click(await screen.findByRole('button', { name: 'Delete' }));
    expect(within(screen.getByRole('dialog')).getByText('The volumes are kept')).toBeInTheDocument();
    expect(screen.getByRole('dialog')).toHaveTextContent('It belongs to sam@example.com in the team payments.');
  });

  it('hands the own cluster over to the team and says what changes', async () => {
    state.role = 'developer';
    state.clusters = state.clusters.map((c) => ({ ...c, owner: 'dana@example.com' }));
    const { user } = renderApp('/clusters/checkout-tests');
    expect(await screen.findByTestId('access')).toHaveTextContent('Only you can connect. To show the cluster to your colleagues, hand it over to the team payments.');
    await user.click(screen.getByRole('button', { name: 'Hand over to the team' }));
    const dialog = screen.getByRole('dialog', { name: 'Hand over to the team' });
    expect(within(dialog).queryByRole('radio')).not.toBeInTheDocument();
    expect(dialog).toHaveTextContent('Everybody who may connect in the team payments gets full access');
    expect(dialog).toHaveTextContent('It counts against the team only, no longer against you.');
    expect(dialog).toHaveTextContent('You cannot take it back.');
    expect(dialog).toHaveTextContent('It can never move to another team.');
    await user.click(within(dialog).getByRole('button', { name: 'Hand over' }));
    await waitFor(() => expect(screen.getByTestId('access')).toHaveTextContent('Everybody who may connect in the team payments can connect.'));
    expect(calls.find((c) => c.method === 'PUT')).toMatchObject({ path: '/api/v1/clusters/checkout-tests/owner', body: { kind: 'Team' }, csrf: '1' });
    expect(screen.queryByRole('button', { name: /owner|Hand over/ })).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Connect' })).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: 'Delete' }));
    expect(screen.getByRole('dialog')).toHaveTextContent('Other people use this cluster');
  });

  it('gives a cluster without a team to a chosen one', async () => {
    state.role = 'developer';
    state.clusters = state.clusters.map((c) => ({ ...c, owner: 'dana@example.com', team: null }));
    const { user } = renderApp('/clusters/demo');
    expect(await screen.findByTestId('access')).toHaveTextContent('hand it over to one of your teams.');
    await user.click(screen.getByRole('button', { name: 'Hand over to a team' }));
    const confirm = within(screen.getByRole('dialog')).getByRole('button', { name: 'Hand over' });
    expect(confirm).toBeDisabled();
    await user.click(screen.getByRole('combobox', { name: 'Team' }));
    expect(await screen.findAllByRole('option', { hidden: true })).toHaveLength(1);
    await user.click(screen.getByRole('option', { name: 'payments', hidden: true }));
    expect(screen.getByTestId('consequences')).toHaveTextContent('It stays in the team payments for good.');
    await user.click(confirm);
    await waitFor(() => expect(screen.getByTestId('access')).toHaveTextContent('Everybody who may connect in the team payments can connect.'));
    expect(calls.find((c) => c.method === 'PUT')?.body).toEqual({ kind: 'Team', name: 'payments' });
  });

  it('lets a lead choose the team or a robot, and shows a refusal', async () => {
    state.role = 'lead';
    const { user } = renderApp('/clusters/payments-integration-environment-eu');
    expect(await screen.findByTestId('access')).toHaveTextContent('Only sam@example.com can connect.');
    await user.click(screen.getByRole('button', { name: 'Change owner' }));
    const dialog = screen.getByRole('dialog');
    expect(within(dialog).getAllByRole('radio')).toHaveLength(2);
    await user.click(within(dialog).getByRole('radio', { name: 'A robot of the team' }));
    expect(within(dialog).getByRole('button', { name: 'Change owner' })).toBeDisabled();
    await choose(user, 'Robot', 'ci');
    server.use(http.put('/api/v1/clusters/:name/owner', () => HttpResponse.json({ code: 'not_found', message: 'robot not found' }, { status: 404 }), { once: true }));
    await user.click(within(dialog).getByRole('button', { name: 'Change owner' }));
    expect(await within(dialog).findByText('robot not found')).toBeInTheDocument();
    await user.click(within(dialog).getByRole('button', { name: 'Change owner' }));
    await waitFor(() => expect(screen.getByTestId('access')).toHaveTextContent('The robot ci and everybody who may connect in the team payments can connect.'));
  });

  it('links the addresses of applications and says what to do about refused fields', async () => {
    renderApp('/clusters/demo');
    const applications = await screen.findByTestId('applications');
    const links = within(applications).getAllByRole('link');
    expect(links.map((a) => a.getAttribute('href'))).toEqual(['https://demo.apps.example.com/', 'https://web--demo.apps.example.com/', 'https://payments-integration-environment-preview--demo.apps.example.com/']);
    for (const a of links) {
      expect(a).toHaveAttribute('rel', expect.stringContaining('noopener noreferrer'));
      expect(a).toHaveAttribute('target', '_blank');
    }
    expect(applications).toHaveTextContent('And 20 more.');
    const refused = screen.getAllByTestId('refused-row');
    expect(refused).toHaveLength(2);
    expect(refused[0]).toHaveTextContent('spec.containers[*].ports[*].hostPort');
    expect(refused[0]).toHaveTextContent('Reach the Pod through a Service');
  });

  it('makes no link and no markup of a name that the cluster cannot have', async () => {
    const names = ['javascript:alert(1)', 'other.apps.example.com', '<img src=x onerror=alert(1)>', 'demo.apps.example.com@evil.example.com'];
    state.clusters = state.clusters.map((c) => ({ ...c, applications: { hostnames: names, count: 4, domain: 'apps.example.com' }, refused: [{ kind: 'Pod', field: '<script>x</script>', count: 1, advice: '<b>no</b>' }] }));
    renderApp('/clusters/demo');
    const applications = await screen.findByTestId('applications');
    expect(within(applications).getAllByTestId('application').map((e) => e.textContent)).toEqual(names);
    expect(within(applications).queryByRole('link')).not.toBeInTheDocument();
    expect(applications.querySelector('img')).toBeNull();
    expect(screen.getByTestId('refused')).toHaveTextContent('<script>x</script>');
    expect(document.querySelector('[data-testid="refused"] script')).toBeNull();
  });

  it('explains how an application gets an address, and when none can', async () => {
    renderApp('/clusters/checkout-tests');
    expect(await screen.findByTestId('applications')).toHaveTextContent('No application has an address yet. Create an HTTPRoute');
    expect(screen.queryByTestId('refused')).not.toBeInTheDocument();
    cleanup();
    state.clusters = state.clusters.map((c) => ({ ...c, conditions: [{ type: 'RoutingReady', status: 'False', reason: 'NoGateway', message: 'this installation has no Gateway for applications', lastTransitionTime: null }] }));
    renderApp('/clusters/checkout-tests');
    expect(await screen.findByTestId('applications')).toHaveTextContent('Applications cannot get an address now.');
    cleanup();
    state.clusters = state.clusters.map((c) => ({ ...c, conditions: [], applications: { hostnames: ['checkout-tests.apps.example.com'], count: 1, domain: null } }));
    renderApp('/clusters/checkout-tests');
    expect(await screen.findByTestId('applications')).toHaveTextContent('The console does not know the domain for applications, so it shows no addresses.');
    expect(within(screen.getByTestId('applications')).queryByRole('link', { name: /checkout-tests/ })).not.toBeInTheDocument();
    cleanup();
    state.clusters = state.clusters.map((c) => ({ ...c, applications: null }));
    renderApp('/clusters/payments-integration-environment-eu');
    await screen.findByTestId('facts');
    expect(screen.queryByTestId('applications')).not.toBeInTheDocument();
  });

  it('says why the rules of the network are not in force', async () => {
    renderApp('/clusters/demo');
    await screen.findByTestId('network');
    expect(screen.queryByTestId('egress-problem')).not.toBeInTheDocument();
    cleanup();
    const message = '198.51.100.0/24 lies inside a range of the host <b>x</b>';
    state.clusters = state.clusters.map((c) => ({ ...c, egressApplied: false, conditions: [{ type: 'EgressApplied', status: 'False', reason: 'EntryNotApplied', message, lastTransitionTime: null }] }));
    renderApp('/clusters/demo');
    expect(await screen.findByTestId('egress-problem')).toHaveTextContent(`EntryNotApplied: ${message}`);
    cleanup();
    state.clusters = state.clusters.map((c) => ({ ...c, conditions: [] }));
    renderApp('/clusters/demo');
    expect(await screen.findByTestId('egress-problem')).toHaveTextContent('The host has not applied them yet.');
  });

  it('says so when the cluster does not exist', async () => {
    renderApp('/clusters/missing');
    expect(await screen.findByText('There is no such cluster')).toBeInTheDocument();
  });

  it('stops polling while the tab is hidden and reads again when shown', async () => {
    const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible');
    state.clusters = state.clusters.map((c) => ({ ...c, phase: 'Provisioning' }));
    renderApp('/clusters/demo');
    await screen.findByRole('heading', { level: 1, name: 'demo' });
    const reads = () => calls.filter((c) => c.path === '/api/v1/clusters/demo').length;
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      visibility.mockReturnValue('hidden');
      act(() => void window.dispatchEvent(new Event('visibilitychange')));
      const before = reads();
      await act(() => vi.advanceTimersByTimeAsync(20_000));
      expect(reads()).toBe(before);
      visibility.mockReturnValue('visible');
      act(() => void window.dispatchEvent(new Event('visibilitychange')));
      await act(() => vi.advanceTimersByTimeAsync(3500));
      expect(reads()).toBeGreaterThan(before);
    } finally {
      vi.useRealTimers();
      visibility.mockRestore();
    }
  });
});

describe('tokens', () => {
  it('creates a token without clusters:connect preselected, shows it once, revokes it', async () => {
    const { user } = renderApp('/tokens');
    await screen.findByText('ci pipeline');
    await user.click(screen.getByRole('button', { name: 'Create token' }));
    let dialog = screen.getByRole('dialog');
    expect(within(dialog).getByRole('checkbox', { name: /clusters:connect/ })).not.toBeChecked();
    expect(within(dialog).getByRole('checkbox', { name: /clusters:read/ })).toBeChecked();
    expect(within(dialog).queryByRole('checkbox', { name: /admin|audit|usage|lead/ })).not.toBeInTheDocument();
    expect(within(dialog).getByText(/never gains one/)).toBeInTheDocument();
    await user.type(within(dialog).getByRole('textbox', { name: /^Name/ }), 'agent');
    await user.click(within(dialog).getByRole('button', { name: 'Create' }));
    expect(await screen.findByTestId('token-value')).toHaveTextContent(MOCK_TOKEN_VALUE);
    dialog = screen.getByRole('dialog');
    expect(within(dialog).getByTestId('mcp-config')).toHaveTextContent(`${window.location.origin}/mcp`);
    expect(within(dialog).getByTestId('mcp-config')).toHaveTextContent(MOCK_TOKEN_VALUE);
    expect(storageDump()).not.toContain(MOCK_TOKEN_VALUE);
    expect(window.location.href).not.toContain(MOCK_TOKEN_VALUE);
    await user.click(within(dialog).getByRole('button', { name: 'I have stored it' }));
    expect(document.body.textContent).not.toContain(MOCK_TOKEN_VALUE);

    await user.click(await screen.findByRole('button', { name: 'Revoke agent' }));
    await user.click(screen.getByRole('button', { name: 'Revoke token' }));
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Revoke agent' })).not.toBeInTheDocument());
    expect(state.tokens.find((t) => t.name === 'agent')?.status).toBe('revoked');
  });
});

describe('robots', () => {
  it('lets a lead create a robot and a token, and delete it with a word about its clusters', async () => {
    state.role = 'lead';
    state.clusters = state.clusters.map((c) => (c.name === 'checkout-tests' ? { ...c, ownerKind: 'Robot' as const, owner: 'ci' } : c));
    const { user } = renderApp('/robots');
    expect(await screen.findByRole('link', { name: 'checkout-tests' })).toBeInTheDocument();
    expect(rows('robot')).toHaveLength(1);
    expect(screen.getByTestId('robot-token')).toHaveTextContent(`created by ${NAMES.lead}`);
    await user.click(screen.getByRole('button', { name: 'Create robot' }));
    await user.type(screen.getByRole('textbox', { name: /^Name/ }), 'nightly');
    await user.click(screen.getByRole('button', { name: 'Create' }));
    await user.click(await screen.findByRole('button', { name: 'Create token for nightly' }));
    const dialog = screen.getByRole('dialog', { name: 'Create a token for nightly' });
    expect(dialog).toHaveTextContent('only on clusters that the robot owns');
    expect(within(dialog).queryByRole('checkbox', { name: /tokens|usage|admin|lead/ })).not.toBeInTheDocument();
    await user.type(within(dialog).getByRole('textbox', { name: /^Name/ }), 'job');
    await user.click(within(dialog).getByRole('button', { name: 'Create' }));
    expect(await screen.findByTestId('token-value')).toHaveTextContent(MOCK_TOKEN_VALUE);
    expect(storageDump()).not.toContain(MOCK_TOKEN_VALUE);
    await user.click(screen.getByRole('button', { name: 'I have stored it' }));
    expect(await screen.findByRole('button', { name: 'Revoke job of nightly' })).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: 'Delete ci' }));
    expect(screen.getByRole('dialog')).toHaveTextContent('Its token stops working at once.');
    expect(screen.getByRole('dialog')).toHaveTextContent('Its cluster stays');
    await user.click(screen.getByRole('button', { name: 'Delete robot' }));
    await waitFor(() => expect(rows('robot')).toHaveLength(1));
    expect(calls.some((c) => c.method === 'DELETE' && c.path === '/api/v1/robots/payments/ci')).toBe(true);
  });

  it('offers a lead only the permissions that they have in the team', async () => {
    state.role = 'lead';
    const all = SCOPES.lead;
    SCOPES.lead = { payments: ['clusters:read', 'clusters:update', 'clusters:delete', 'teams:lead'] };
    try {
      const { user } = renderApp('/robots');
      await user.click(await screen.findByRole('button', { name: 'Create token for ci' }));
      const dialog = screen.getByRole('dialog', { name: 'Create a token for ci' });
      expect(within(dialog).getAllByRole('checkbox')).toHaveLength(3);
      expect(within(dialog).queryByRole('checkbox', { name: /connect|create/ })).not.toBeInTheDocument();
      expect(within(dialog).getByTestId('withheld')).toHaveTextContent('Not available: clusters:connect, clusters:create.');
    } finally {
      SCOPES.lead = all;
    }
  });

  it('is not offered to a developer', async () => {
    state.role = 'developer';
    renderApp('/robots');
    expect(await screen.findByText('Robots are managed by the lead of a team.')).toBeInTheDocument();
    expect(screen.queryByRole('link', { name: 'Robots' })).not.toBeInTheDocument();
    expect(screen.queryByRole('link', { name: 'People' })).not.toBeInTheDocument();
  });
});

describe('reserved names', () => {
  it('are freed by an administrator after a warning', async () => {
    const { user } = renderApp('/names');
    await waitFor(() => expect(rows('name-row')).toHaveLength(3));
    expect(screen.getByText('payments/ci (robot)')).toBeInTheDocument();
    expect(screen.getByText('an account that was released')).toBeInTheDocument();
    await user.type(screen.getByRole('textbox', { name: 'Search by name or owner' }), 'sam@');
    expect(rows('name-row')).toHaveLength(1);
    await user.click(screen.getByRole('button', { name: /^Free checkout-load-test/ }));
    const dialog = screen.getByRole('dialog');
    expect(dialog).toHaveTextContent('Bookmarks and cookies of the old applications can then reach those of the next cluster.');
    expect(dialog).toHaveTextContent('sam@example.com');
    expect(calls.some((c) => c.method === 'DELETE')).toBe(false);
    await user.click(within(dialog).getByRole('button', { name: 'Free name' }));
    expect(await screen.findByText('No name matches')).toBeInTheDocument();
    expect(calls.filter((c) => c.method === 'DELETE').map((c) => c.path)).toEqual(['/api/v1/names/checkout-load-test-of-the-spring-release']);
  });

  it('are not for a developer', async () => {
    state.role = 'developer';
    renderApp('/names');
    expect(await screen.findByText('Only an administrator can open this page.')).toBeInTheDocument();
    expect(screen.queryByRole('link', { name: 'Reserved names' })).not.toBeInTheDocument();
    expect(calls.some((c) => c.path === '/api/v1/names')).toBe(false);
  });
});

describe('a person who leaves', () => {
  it('loses the tokens that they created for robots', async () => {
    const { user } = renderApp(`/people/${encodeURIComponent(NAMES.lead)}`);
    expect(await screen.findByTestId('access-left')).toHaveTextContent('Also 1 active token of robots that this person created.');
    await user.click(screen.getByRole('button', { name: 'End access' }));
    const dialog = screen.getByRole('dialog');
    expect(dialog).toHaveTextContent('1 token of robots ends too');
    await user.click(within(dialog).getByRole('button', { name: 'End access' }));
    await waitFor(() => expect(screen.getByTestId('access-left')).toHaveTextContent('No browser session and no active token.'));
    expect(await screen.findByText('These robots lost a token: payments/ci')).toBeInTheDocument();
    expect(state.robots.find((r) => r.name === 'ci')?.tokens.map((t) => t.status)).toEqual(['revoked']);
  });

  it('loses access and hands over every cluster from one page', async () => {
    const [demo] = state.clusters;
    if (demo) state.clusters.push({ ...demo, name: 'notes', owner: 'sam@example.com' });
    const { user } = renderApp('/people');
    await user.click(await screen.findByRole('link', { name: 'sam@example.com' }));
    expect(await screen.findByTestId('access-left')).toHaveTextContent('2 browser sessions and 0 active tokens.');
    await user.click(screen.getByRole('button', { name: 'End access' }));
    await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'End access' }));
    await waitFor(() => expect(screen.getByTestId('access-left')).toHaveTextContent('No browser session and no active token.'));

    expect(screen.getByRole('button', { name: 'Release name' })).toBeDisabled();
    await user.click(screen.getByRole('button', { name: 'Hand over all' }));
    expect(screen.getByRole('dialog')).toHaveTextContent('One cluster has no team and stays with this person. Choose a team for it on its own.');
    await user.click(screen.getByRole('button', { name: 'Change owner' }));
    await waitFor(() => expect(rows('owned-cluster')).toHaveLength(1));
    await user.click(screen.getByRole('button', { name: 'Change owner of notes' }));
    const dialog = screen.getByRole('dialog');
    await user.click(within(dialog).getByRole('radio', { name: 'Another person' }));
    await user.type(within(dialog).getByRole('textbox', { name: /Person/ }), 'kim@example.com');
    expect(dialog).toHaveTextContent('Only kim@example.com can connect after this.');
    await user.click(within(dialog).getByRole('button', { name: 'Change owner' }));
    expect(await screen.findByText('This person owns no cluster.')).toBeInTheDocument();
    expect(calls.filter((c) => c.method === 'PUT').map((c) => c.body)).toEqual([{ kind: 'Team' }, { kind: 'User', name: 'kim@example.com' }]);
    await user.click(screen.getByRole('button', { name: 'Release name' }));
    await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Release name' }));
    await waitFor(() => expect(screen.getByTestId('account')).toHaveTextContent('No account holds this name.'));
    expect(calls.some((c) => c.method === 'DELETE' && c.path === '/api/v1/people/sam%40example.com/account')).toBe(true);
  });
});

describe('tokens of other people', () => {
  it('lets an administrator filter by owner and revoke all of one person', async () => {
    const [first] = state.tokens;
    if (first) state.tokens.push({ ...first, id: 'a', name: 'one', owner: 'sam@example.com' }, { ...first, id: 'b', name: 'two', owner: 'sam@example.com' });
    const { user } = renderApp('/tokens');
    await choose(user, 'Owner', 'sam@example.com');
    expect(rows('token-row')).toHaveLength(3);
    await user.click(screen.getByRole('button', { name: 'Revoke all of this person' }));
    expect(screen.getByRole('dialog')).toHaveTextContent('All 2 active tokens of sam@example.com');
    await user.click(screen.getByRole('button', { name: 'Revoke all' }));
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Revoke all of this person' })).not.toBeInTheDocument());
    expect(calls.some((c) => c.method === 'DELETE' && c.path === '/api/v1/tokens?owner=sam%40example.com&kind=User')).toBe(true);
    expect(state.tokens.filter((t) => t.status === 'active').map((t) => t.owner)).toEqual(['alex@example.com']);
  });

  it('gives a developer no owner filter', async () => {
    state.role = 'developer';
    renderApp('/tokens');
    await screen.findByText('No tokens');
    expect(screen.queryByRole('combobox', { name: 'Owner' })).not.toBeInTheDocument();
  });
});

describe('audit', () => {
  it('filters and pages', async () => {
    const { user } = renderApp('/audit');
    await screen.findByRole('button', { name: 'Load older events' });
    expect(rows('audit-row')).toHaveLength(4);
    await user.click(screen.getByRole('button', { name: 'Load older events' }));
    await waitFor(() => expect(rows('audit-row')).toHaveLength(6));
    await user.type(screen.getByRole('textbox', { name: /^Cluster/ }), 'demo');
    await user.click(within(screen.getByRole('form', { name: 'Filters' })).getByRole('button', { name: 'Search' }));
    await waitFor(() => expect(rows('audit-row')).toHaveLength(2));
  });

  it('is denied without audit:read', async () => {
    state.role = 'developer';
    renderApp('/audit');
    expect(await screen.findByText('Your role does not include audit:read.')).toBeInTheDocument();
    expect(calls.some((c) => c.path.startsWith('/api/v1/audit'))).toBe(false);
  });
});

describe('sign-in and other pages', () => {
  it('asks to sign in without a session', async () => {
    state.signedOut = true;
    renderApp('/tokens');
    expect(await screen.findByRole('link', { name: 'Sign in with single sign-on' })).toHaveAttribute('href', '/auth/login?return=%2Ftokens');
  });

  it('explains that SSO is not configured', async () => {
    state.signedOut = true;
    state.ssoOff = true;
    renderApp('/');
    expect(await screen.findByText('Sign-in is not configured')).toBeInTheDocument();
  });

  it('shows why a sign-in failed, without touching the session', async () => {
    renderApp('/?loginError=no_access');
    expect(await screen.findByText(/none of your groups has a role in this console/)).toBeInTheDocument();
    expect(calls).toHaveLength(0);
  });

  it('shows a refused person which groups arrived, and whom to ask', async () => {
    state.signedOut = true;
    state.refusedSignIn = { name: 'nia@example.com', groups: ['staff', '<b>interns</b>'], groupCount: 4 };
    renderApp('/?loginError=no_access');
    const arrived = await screen.findByTestId('arrived');
    expect(arrived).toHaveTextContent('nia@example.com');
    expect(within(arrived).getAllByRole('listitem').map((li) => li.textContent)).toEqual(['staff', '<b>interns</b>']);
    expect(arrived).toHaveTextContent('And 2 more that are not shown.');
    expect(screen.getByTestId('support')).toHaveTextContent('Platform team, chat channel #platform');
    cleanup();
    renderApp('/?loginError=failed');
    await screen.findByTestId('support');
    expect(screen.queryByTestId('arrived')).not.toBeInTheDocument();
  });

  it('leads a person without any role to a new sign-in', async () => {
    server.use(http.get('/api/v1/me', () => HttpResponse.json({ code: 'forbidden', message: 'no role' }, { status: 403 })));
    renderApp('/');
    expect(await screen.findByText(/none of your groups has a role in this console/)).toBeInTheDocument();
    expect(screen.getByRole('link', { name: 'Sign in again' })).toHaveAttribute('href', '/auth/login?return=%2F');
  });

  it('shows no contact when none is configured', async () => {
    state.role = 'viewer';
    server.use(http.get('/api/v1/info', () => HttpResponse.json({ ...infoFor('viewer'), support: { text: null, url: null } })));
    renderApp('/');
    expect(await screen.findByTestId('ask-administrator')).toHaveTextContent(/for the developer role\.$/);
    expect(screen.queryByTestId('support')).not.toBeInTheDocument();
  });

  it('returns to sign-in when the session ends while in use', async () => {
    const { user } = renderApp('/');
    await listed('demo');
    state.signedOut = true;
    await user.click(screen.getByRole('link', { name: 'Tokens' }));
    expect(await screen.findByRole('link', { name: 'Sign in with single sign-on' })).toBeInTheDocument();
  });

  it('has not-found and about pages', async () => {
    renderApp('/nowhere');
    expect(await screen.findByText('There is nothing here')).toBeInTheDocument();
  });

  it('shows version and access on About', async () => {
    renderApp('/about');
    expect(await screen.findByText('Your access')).toBeInTheDocument();
    expect(screen.getByText('1.37')).toBeInTheDocument();
    cleanup();
    state.role = 'lead';
    renderApp('/about');
    expect(within(await screen.findByRole('list', { name: 'Groups' })).getAllByRole('listitem').map((li) => li.textContent)).toEqual(['staff', 'payments-developers', 'payments-leads']);
    expect(screen.getByTestId('team-row')).toHaveTextContent(/payments.*developer, lead.*teams:lead/);
  });
});

describe('usage', () => {
  it('shows a member the team totals without names', async () => {
    state.role = 'developer';
    const { user } = renderApp('/usage');
    expect(await screen.findByText('Your quota')).toBeInTheDocument();
    expect(screen.queryByText('All')).not.toBeInTheDocument();
    expect(screen.queryByRole('link', { name: 'Overview' })).not.toBeInTheDocument();
    await user.click(screen.getByText('Team'));
    expect(await screen.findByText('Quota of the team payments')).toBeInTheDocument();
    expect(screen.getByText('75 % storage')).toBeInTheDocument();
    expect(screen.getByText(/visible to the leads of the team/)).toBeInTheDocument();
    expect(document.body.textContent).not.toMatch(/sam@example\.com|lea@example\.com/);
  });

  it('shows a lead the members of their team, the highest share first', async () => {
    state.role = 'lead';
    renderApp('/usage?scope=team%3Apayments');
    await screen.findByText('Members with clusters');
    expect(rows('usage-member').map((r) => r.textContent)).toEqual([expect.stringMatching(/sam@example\.com.*62\.5 % storage/), expect.stringMatching(/lea@example\.com.*16\.7 % clusters/)]);
    expect(rows('usage-cluster')).toHaveLength(2);
    const idle = rows('usage-cluster').find((r) => r.textContent.includes('checkout-tests'));
    expect(idle).toHaveTextContent('12 days ago');
    expect(idle).toHaveTextContent(/in \d+ days/);
  });

  it('compares clusters by one resource', async () => {
    const { user } = renderApp('/usage?scope=team%3Apayments');
    await screen.findByText('Members with clusters');
    const names = () => rows('usage-cluster').map((r) => /payments-integration|checkout/.exec(r.textContent)?.[0]);
    await choose(user, 'Compare by', 'Share of storage used');
    expect(names()).toEqual(['checkout', 'payments-integration']);
    expect(rows('usage-cluster')[0]).toHaveTextContent('6Gi of 10Gi');
  });

  it('answers another team like a missing one', async () => {
    state.role = 'lead';
    renderApp('/usage?scope=team%3Asearch');
    expect(await screen.findByText('Not found')).toBeInTheDocument();
  });

  it('lets an administrator filter everybody and open one person', async () => {
    const { user } = renderApp('/usage?scope=all');
    await screen.findByTestId('installation');
    expect(screen.getAllByText(/[0-9a-z] allocatable$/i)).toHaveLength(2);
    expect(screen.getByTestId('host')).toHaveTextContent('3 schedulable nodes offer');
    expect(screen.getByTestId('host')).toHaveTextContent('Other workloads share it');
    expect(rows('usage-subject')[0]).toHaveTextContent('payments');
    expect(rows('usage-subject').find((r) => r.textContent.includes('sam@'))).toHaveTextContent('66.7 % CPU');
    await user.type(screen.getByRole('textbox', { name: 'Filter by name' }), 'sam');
    expect(rows('usage-subject')).toHaveLength(1);
    await user.click(screen.getByRole('link', { name: 'sam@example.com' }));
    expect(await screen.findByText('Quota of sam@example.com')).toBeInTheDocument();
    expect(calls.some((c) => c.path === '/api/v1/usage?scope=owner%3Asam%40example.com')).toBe(true);
  });
});

describe('overview', () => {
  it('counts what needs attention', async () => {
    const payments = state.clusters.find((c) => c.name === 'demo');
    if (payments) payments.team = 'payments';
    renderApp('/overview');
    expect(await screen.findByTestId('disorder')).toHaveTextContent('payments-integration-environment-eu');
    expect(screen.getByTestId('expiring')).toHaveTextContent('demo');
    expect(screen.getByTestId('idle')).toHaveTextContent('checkout-tests');
    expect(screen.getByTestId('quotas')).toHaveTextContent('payments');
    expect(screen.getByTestId('states')).toHaveTextContent('3Ready');
  });

  it('counts the fleet by team and profile and finds unused budgets', async () => {
    renderApp('/overview');
    await screen.findByTestId('capacity');
    const payments = rows('by-team').find((x) => x.textContent.includes('payments'));
    expect(payments).toHaveTextContent('0 of 10');
    expect(payments).toHaveTextContent('0 of 20Gi');
    expect(screen.getByRole('link', { name: 'No team' })).toHaveAttribute('href', '/?team=No%20team');
    expect(rows('by-profile')).toHaveLength(2);
    expect(within(screen.getByTestId('unused')).getAllByRole('listitem')[0]).toHaveTextContent(/checkout-tests.*2 CPU · 4Gi memory · 4Gi storage unused/);
    expect(screen.getByTestId('capacity')).toHaveTextContent('14 granted and 1.5 used of 48 allocatable');
  });

  it('links the rest of a long list to all of it', async () => {
    const blocked = state.clusters.find((c) => c.phase === 'Blocked');
    if (blocked) state.clusters.push(...Array.from({ length: 12 }, (_, i) => ({ ...blocked, name: `stuck-${String(i)}` })));
    const { user } = renderApp('/overview');
    await user.click(await screen.findByRole('link', { name: 'and 4 more: Not in order' }));
    expect(await screen.findByRole('heading', { name: 'Not in order' })).toBeInTheDocument();
    expect(rows('usage-cluster')).toHaveLength(14);
  });

  it('gives an auditor no link that leads nowhere', async () => {
    state.role = 'auditor';
    renderApp('/overview');
    expect(await screen.findByTestId('disorder')).toHaveTextContent('payments-integration-environment-eu');
    expect(screen.queryAllByRole('link').filter((l) => l.getAttribute('href')?.startsWith('/clusters/'))).toHaveLength(0);
    cleanup();
    renderApp('/usage?scope=all&show=idle');
    expect(await screen.findByTestId('usage-cluster')).toHaveTextContent('checkout-tests');
    expect(screen.queryByRole('link', { name: 'checkout-tests' })).not.toBeInTheDocument();
  });

  it('is denied without usage:read for everything', async () => {
    state.role = 'lead';
    renderApp('/overview');
    expect(await screen.findByText('Access denied')).toBeInTheDocument();
    expect(calls.some((c) => c.path.startsWith('/api/v1/usage'))).toBe(false);
  });
});

describe('sign-in of a program', () => {
  const enter = async (user: User, code: string) => {
    await user.type(await screen.findByRole('textbox', { name: /^Code/ }), code);
    await user.click(screen.getByRole('button', { name: 'Continue' }));
  };
  const decisions = () => calls.filter((c) => c.path.endsWith('/logins/decide'));

  it('shows what is confirmed and decides nothing before the button', async () => {
    const { user } = renderApp('/login');
    await enter(user, 'bcdfghjk');
    const table = await screen.findByRole('table', { name: 'Sign-in' });
    expect(table).toHaveTextContent('203.0.113.24');
    expect(table).toHaveTextContent('sams-laptop (as the program says)');
    expect(table).toHaveTextContent('clusters:connect');
    expect(screen.queryByText(/another address/)).not.toBeInTheDocument();
    expect(screen.queryByRole('checkbox')).not.toBeInTheDocument();
    expect(decisions()).toHaveLength(0);
    expect(storageDump() + window.location.href).not.toContain('BCDF');
    await user.click(screen.getByRole('button', { name: 'Confirm sign-in' }));
    expect(await screen.findByText('The program is signed in')).toBeInTheDocument();
    expect(decisions().map((c) => [c.body, c.csrf])).toEqual([[{ code: MOCK_CODE, confirm: true }, '1']]);
  });

  it('asks once more when the program runs at another address', async () => {
    state.loginSameAddress = false;
    const { user } = renderApp('/login');
    await enter(user, MOCK_CODE);
    const box = (await screen.findByText('The program runs at another address')).closest('[role="alert"]');
    expect(box).toHaveTextContent('203.0.113.24');
    const confirm = screen.getByRole('button', { name: 'Confirm sign-in' });
    expect(confirm).toBeDisabled();
    const own = screen.getByRole('checkbox', { name: 'I ran fastcluster login myself on the machine at 203.0.113.24' });
    await user.click(own);
    expect(confirm).toBeEnabled();
    await user.click(own);
    expect(confirm).toBeDisabled();
    expect(decisions()).toHaveLength(0);
    await user.click(screen.getByRole('button', { name: 'Refuse' }));
    expect(await screen.findByText('The sign-in is refused')).toBeInTheDocument();
    expect(decisions().map((c) => c.body)).toEqual([{ code: MOCK_CODE, confirm: false }]);
  });

  it('does not take an unknown address for the own one', async () => {
    state.loginSameAddress = null;
    const { user } = renderApp('/login');
    await enter(user, MOCK_CODE);
    expect(await screen.findByText('The console cannot tell where the program runs')).toBeInTheDocument();
    expect(screen.queryByText(/203\.0\.113\.24/)).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Confirm sign-in' })).toBeDisabled();
    await user.click(screen.getByRole('checkbox', { name: 'I ran fastcluster login myself' }));
    await user.click(screen.getByRole('button', { name: 'Confirm sign-in' }));
    expect(await screen.findByText('The program is signed in')).toBeInTheDocument();
  });

  it('says that a code does not work and takes another one', async () => {
    const { user } = renderApp('/login');
    await enter(user, 'ZZZZZZZZ');
    expect(await screen.findByText('This code does not work')).toBeInTheDocument();
    await user.clear(screen.getByRole('textbox', { name: /^Code/ }));
    await enter(user, MOCK_CODE);
    await screen.findByRole('table', { name: 'Sign-in' });
    state.loginPending = false;
    await user.click(screen.getByRole('button', { name: 'Confirm sign-in' }));
    expect(await screen.findByText('This code does not work')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Confirm sign-in' })).not.toBeInTheDocument();
  });

  it('takes no code from the address', async () => {
    renderApp(`/login?code=${MOCK_CODE}`);
    expect(await screen.findByRole('textbox', { name: /^Code/ })).toHaveValue('');
    expect(calls.filter((c) => c.path.includes('/logins'))).toHaveLength(0);
  });

  it('is not for somebody who cannot create tokens', async () => {
    state.role = 'auditor';
    renderApp('/login');
    expect(await screen.findByText('You cannot sign in a program')).toBeInTheDocument();
  });
});

describe('local accounts', () => {
  const assign = vi.mocked(loadPage);
  beforeEach(() => void assign.mockReset());

  async function signIn(user: ReturnType<typeof renderApp>['user'], name: string, password: string): Promise<void> {
    await user.type(await screen.findByRole('textbox', { name: /^Name/ }), name);
    await user.type(screen.getByLabelText(/^Password/), password);
    await user.click(screen.getByRole('button', { name: 'Sign in' }));
  }

  it('sign in with a name and a password, and go on to the page that was asked for', async () => {
    Object.assign(state, { signedOut: true, localOn: true, ssoOff: true });
    const { user } = renderApp('/tokens');
    await signIn(user, 'noor@example.com', 'wrong');
    expect(await within(screen.getByRole('main')).findByRole('alert')).toHaveTextContent('The name or the password is wrong, or sign-in is blocked for now.');
    expect(screen.queryByRole('link', { name: /single sign-on/ })).not.toBeInTheDocument();
    expect(screen.getByLabelText(/^Password/)).toHaveValue('');
    await user.type(screen.getByLabelText(/^Password/), MOCK_PASSWORD);
    await user.click(screen.getByRole('button', { name: 'Sign in' }));
    await waitFor(() => expect(assign).toHaveBeenCalledWith('/tokens'));
    expect(calls.filter((c) => c.path === '/api/v1/sign-in').every((c) => c.csrf === '1')).toBe(true);
  });

  it('change a one-time password in the same step', async () => {
    Object.assign(state, { signedOut: true, localOn: true });
    Object.assign(state.local['noor@example.com'] ?? {}, { mustChangePassword: true });
    const { user } = renderApp('/');
    expect(await screen.findByRole('link', { name: 'Sign in with single sign-on' })).toBeInTheDocument();
    await signIn(user, 'noor@example.com', MOCK_PASSWORD);
    const button = await screen.findByRole('button', { name: 'Change password and sign in' });
    await user.type(screen.getByLabelText(/^New password \*?$|^New password$/), 'password1234');
    await user.type(screen.getByLabelText(/^New password again/), 'password123x');
    expect(screen.getByText('The two passwords differ')).toBeInTheDocument();
    expect(button).toBeDisabled();
    await user.type(screen.getByLabelText(/^New password again/), '{Backspace}4');
    await user.click(button);
    expect(await within(screen.getByRole('main')).findByRole('alert')).toHaveTextContent('this password is too common');
    expect(assign).not.toHaveBeenCalled();
    await user.type(screen.getByLabelText(/^New password \*?$|^New password$/), ' and more');
    await user.type(screen.getByLabelText(/^New password again/), ' and more');
    await user.click(button);
    await waitFor(() => expect(assign).toHaveBeenCalledWith('/'));
  });

  it('are added by an administrator, with a password that is shown once', async () => {
    const { user } = renderApp('/people');
    await user.click(await screen.findByRole('button', { name: 'Add person' }));
    const dialog = screen.getByRole('dialog');
    await user.type(within(dialog).getByRole('textbox', { name: /^Name/ }), 'sam@example.com');
    await user.click(within(dialog).getByRole('button', { name: 'Add person' }));
    expect(await within(dialog).findByRole('alert')).toHaveTextContent('another account has this name');
    await user.clear(within(dialog).getByRole('textbox', { name: /^Name/ }));
    await user.type(within(dialog).getByRole('textbox', { name: /^Name/ }), 'ira');
    await user.type(within(dialog).getByRole('combobox', { name: /^Groups/ }), 'payments-dev');
    await user.click(await screen.findByRole('option', { name: 'payments-developers', hidden: true }));
    await user.click(within(dialog).getByRole('button', { name: 'Add person' }));
    expect(await screen.findByTestId('one-time-password')).toHaveTextContent(MOCK_ONE_TIME);
    expect(calls.filter((c) => c.method === 'POST').at(-1)?.body).toEqual({ name: 'ira', groups: ['payments-developers'] });
    await user.click(screen.getByRole('button', { name: 'Done' }));
    await waitFor(() => expect(screen.queryByText(MOCK_ONE_TIME)).not.toBeInTheDocument());
    await user.click(await screen.findByRole('link', { name: 'ira' }));
    expect(await screen.findByTestId('local-account')).toHaveTextContent('one-time password');
    expect(screen.getByTestId('local-account')).toHaveTextContent('It works until');
  });

  it('are unlocked by an administrator after failed attempts', async () => {
    Object.assign(state.local['noor@example.com'] ?? {}, { blocked: [{ knownBrowser: false, step: 3, since: new Date(Date.now() - 3_600_000).toISOString(), clientAddress: '203.0.113.9' }, { knownBrowser: true, step: 1, since: new Date().toISOString(), clientAddress: '198.51.100.7' }] });
    const { user } = renderApp('/people');
    expect(await screen.findByText('Sign-in blocked')).toBeVisible();
    await user.click(screen.getByRole('link', { name: 'noor@example.com' }));
    const box = await screen.findByTestId('sign-in-blocked');
    expect(box).toHaveTextContent('Step 3 of 3, until somebody unlocks it');
    expect(box).toHaveTextContent('last attempt from 203.0.113.9');
    expect(box).toHaveTextContent('A browser that the person has used before: Step 1 of 3');
    await user.click(within(box).getByRole('button', { name: 'Unlock noor@example.com' }));
    await waitFor(() => expect(screen.queryByTestId('sign-in-blocked')).not.toBeInTheDocument());
  });

  it('are unlocked by a lead on the page of the team, without the list of everybody', async () => {
    state.role = 'lead';
    Object.assign(state.local['noor@example.com'] ?? {}, { blocked: [{ knownBrowser: false, step: 2, since: new Date().toISOString(), clientAddress: '203.0.113.9' }] });
    const { user } = renderApp('/usage?scope=team:payments');
    const card = await screen.findByTestId('blocked-person');
    expect(card).toHaveTextContent('noor@example.com');
    await user.click(within(card).getByRole('button', { name: 'Unlock noor@example.com' }));
    await waitFor(() => expect(screen.queryByTestId('blocked-person')).not.toBeInTheDocument());
    expect(calls.some((c) => c.path.endsWith('/people'))).toBe(false);
  });

  it('show when a one-time password does not work any more', async () => {
    Object.assign(state.local['noor@example.com'] ?? {}, { mustChangePassword: true, passwordUntil: new Date(Date.now() - 1000).toISOString() });
    renderApp('/people/noor%40example.com');
    expect(await screen.findByTestId('local-account')).toHaveTextContent('does not work any more');
  });

  it('lead from a reset to disabling when somebody else has used the account', async () => {
    const { user } = renderApp('/people/noor%40example.com');
    await user.click(await screen.findByRole('button', { name: 'Reset password' }));
    await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Disable the account' }));
    expect(await screen.findByRole('dialog', { name: 'Disable the account' })).toBeVisible();
    await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Disable' }));
    await waitFor(() => expect(state.local['noor@example.com']?.disabled).toBe(true));
  });

  it('lose groups that no access rule names, and say so before', async () => {
    Object.assign(state.local['noor@example.com'] ?? {}, { groups: ['payments-developers', 'of-last-year'] });
    const { user } = renderApp('/people/noor%40example.com');
    await user.click(await screen.findByRole('button', { name: 'Change groups' }));
    expect(within(screen.getByRole('dialog')).getByRole('alert')).toHaveTextContent('of-last-year');
    await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(state.local['noor@example.com']?.groups).toEqual(['payments-developers']));
  });

  it('can be changed, disabled, enabled and deleted', async () => {
    const { user } = renderApp('/people/noor%40example.com');
    await user.click(await screen.findByRole('button', { name: 'Reset password' }));
    await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Reset password' }));
    expect(await screen.findByTestId('one-time-password')).toHaveTextContent(MOCK_ONE_TIME);
    await user.click(screen.getByRole('button', { name: 'Done' }));
    await user.click(screen.getByRole('button', { name: 'Change groups' }));
    await user.type(within(screen.getByRole('dialog')).getByRole('combobox', { name: /^Groups/ }), '{Backspace}');
    await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Save' }));
    expect(await screen.findByText(/No access rule gives a role/)).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: 'Disable' }));
    await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Disable' }));
    await waitFor(() => expect(screen.getByTestId('local-account')).toHaveTextContent('This local account is disabled'));
    await user.click(screen.getByRole('button', { name: 'Enable' }));
    await waitFor(() => expect(screen.getByRole('button', { name: 'Disable' })).toBeInTheDocument());
    expect(screen.queryByText('1. Identity provider')).not.toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: 'Delete account' }));
    await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Delete account' }));
    await waitFor(() => expect(state.local).toEqual({}));
  });

  it('change their own password on About, and other people have no such button', async () => {
    state.localMe = true;
    const { user } = renderApp('/about');
    await user.click(await screen.findByRole('button', { name: 'Change password' }));
    const dialog = screen.getByRole('dialog');
    await user.type(within(dialog).getByLabelText(/^Present password/), MOCK_PASSWORD);
    await user.type(within(dialog).getByLabelText(/^New password \*?$|^New password$/), 'seven green lamps');
    await user.type(within(dialog).getByLabelText(/^New password again/), 'seven green lamps');
    await user.click(within(dialog).getByRole('button', { name: 'Change password' }));
    expect(await screen.findByText('Password changed')).toBeInTheDocument();
    cleanup();
    state.localMe = false;
    renderApp('/about');
    await screen.findByText('Groups that the identity provider sent');
    expect(screen.queryByRole('button', { name: 'Change password' })).not.toBeInTheDocument();
  });

  it('never send a person to another site after the sign-in', () => {
    expect(returnPath('/auth/login?return=%2Ftokens%3Fa%3D1')).toBe('/tokens?a=1');
    for (const bad of ['//evil.example', '/\\evil.example', 'https://evil.example/', 'javascript:alert(1)']) {
      expect(returnPath(`/auth/login?return=${encodeURIComponent(bad)}`)).toBe('/');
    }
  });
});
