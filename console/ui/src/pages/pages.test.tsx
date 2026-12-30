import { act, cleanup, screen, waitFor, within } from '@testing-library/react';
import { http, HttpResponse } from 'msw';
import { describe, expect, it, vi } from 'vitest';
import { calls, MOCK_TOKEN_VALUE, state } from '../mocks/handlers';
import { server } from '../mocks/node';
import { renderApp } from '../test/render';

const rows = (id: string) => screen.queryAllByTestId(id);
const storageDump = () => JSON.stringify([window.localStorage, window.sessionStorage].map((s) => Object.keys(s).map((k) => [k, s.getItem(k)])));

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
    await screen.findByRole('link', { name: 'web-00' });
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

  it('says that the list may be out of date', async () => {
    renderApp('/');
    await screen.findByRole('link', { name: 'demo' });
    expect(screen.queryByText('These clusters may be out of date')).not.toBeInTheDocument();
    cleanup();
    state.staleSince = new Date(Date.now() - 5 * 60_000).toISOString();
    renderApp('/');
    expect(await screen.findByText(/what it knew 5 min/)).toBeInTheDocument();
  });

  it('lists all clusters for an administrator and narrows to their own', async () => {
    const { user } = renderApp('/');
    await screen.findByRole('link', { name: 'demo' });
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
    expect(await screen.findByText(/Ask an administrator for the developer role/)).toBeInTheDocument();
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

describe('new cluster', () => {
  it('says how long the profile lets it live, validates and creates', async () => {
    const { user } = renderApp('/new');
    expect(await screen.findByTestId('lifetime')).toHaveTextContent('The cluster ends 7d after it is created. Its volumes and all data are deleted with it.');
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

  it('shows the server refusal', async () => {
    const { user } = renderApp('/new');
    await user.type(await screen.findByRole('textbox', { name: /^Name/ }), 'ranking');
    await choose(user, 'Team', 'No team');
    await user.click(screen.getByRole('button', { name: 'Create cluster' }));
    expect(await screen.findByText('this cluster name is not available')).toBeInTheDocument();
  });
});

describe('cluster', () => {
  it('shows only the actions the server allows', async () => {
    renderApp('/clusters/payments-integration-environment-eu');
    expect(await screen.findByRole('button', { name: /Delete/ })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Kubeconfig' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Keep' })).not.toBeInTheDocument();
    expect(screen.getByTestId('facts')).not.toHaveTextContent('Last kept');
  });

  it('keeps the kubeconfig out of storage and drops it with the dialog', async () => {
    const create = vi.fn(() => 'blob:mock');
    URL.createObjectURL = create;
    URL.revokeObjectURL = () => undefined;
    const { user } = renderApp('/clusters/demo');
    await user.click(await screen.findByRole('button', { name: 'Kubeconfig' }));
    expect(screen.getByText(/A temporary kubeconfig is a secret/)).toBeInTheDocument();
    expect(calls.some((c) => c.path.endsWith('/kubeconfig'))).toBe(false);
    await user.click(screen.getByRole('button', { name: 'Get temporary kubeconfig' }));
    const readyBox = await screen.findByTestId('kubeconfig-ready');
    expect(readyBox).toHaveTextContent(/It expires/);
    expect(readyBox).toHaveTextContent(/at most 24 hours/);
    expect(within(readyBox).getByTestId('kubeconfig-commands')).toHaveTextContent('export KUBECONFIG=~/Downloads/demo.kubeconfig.yaml kubectl get pods --all-namespaces');
    expect(document.body.textContent).not.toContain('apiVersion');
    await user.click(within(readyBox).getByRole('button', { name: 'Download file' }));
    expect(create).toHaveBeenCalledOnce();
    expect(storageDump()).not.toContain('apiVersion');
    await user.click(within(readyBox).getByRole('button', { name: 'Done' }));
    await user.click(screen.getByRole('button', { name: 'Kubeconfig' }));
    expect(screen.queryByTestId('kubeconfig-ready')).not.toBeInTheDocument();
  });

  it('closes the secret dialog when the page is left', async () => {
    const { user } = renderApp('/clusters/demo');
    await user.click(await screen.findByRole('button', { name: 'Kubeconfig' }));
    act(() => void window.dispatchEvent(new Event('pagehide')));
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
  });

  it('keeps, where the server shows it, and deletes with a typed name', async () => {
    state.keep = true;
    const { user } = renderApp('/clusters/demo');
    await user.click(await screen.findByRole('button', { name: 'Keep' }));
    expect(await screen.findByText(/It still ends/)).toBeInTheDocument();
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

  it('names the owner and the team of a foreign cluster, and says that it keeps its volumes', async () => {
    const { user } = renderApp('/clusters/payments-integration-environment-eu');
    await user.click(await screen.findByRole('button', { name: 'Delete' }));
    expect(within(screen.getByRole('dialog')).getByText('The volumes are kept')).toBeInTheDocument();
    expect(screen.getByRole('dialog')).toHaveTextContent('It belongs to sam@example.com in the team payments.');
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
    expect(within(dialog).queryByRole('checkbox', { name: /admin|audit|usage|clusters:update/ })).not.toBeInTheDocument();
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
    expect(calls.some((c) => c.method === 'DELETE' && c.path === '/api/v1/tokens?owner=sam%40example.com')).toBe(true);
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
    expect(await screen.findByText(/you have no role in this console/)).toBeInTheDocument();
    expect(calls).toHaveLength(0);
  });

  it('returns to sign-in when the session ends while in use', async () => {
    const { user } = renderApp('/');
    await screen.findByRole('link', { name: 'demo' });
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
    expect(await screen.findByTestId('blocked')).toHaveTextContent('payments-integration-environment-eu');
    expect(screen.getByTestId('expiring')).toHaveTextContent('demo');
    expect(screen.getByTestId('idle')).toHaveTextContent('checkout-tests');
    expect(screen.getByTestId('quotas')).toHaveTextContent('payments');
    expect(screen.getByTestId('states')).toHaveTextContent('3Ready');
  });

  it('links the rest of a long list to all of it', async () => {
    const blocked = state.clusters.find((c) => c.phase === 'Blocked');
    if (blocked) state.clusters.push(...Array.from({ length: 12 }, (_, i) => ({ ...blocked, name: `stuck-${String(i)}` })));
    const { user } = renderApp('/overview');
    await user.click(await screen.findByRole('link', { name: 'and 3 more: Blocked' }));
    expect(await screen.findByRole('heading', { name: 'Blocked' })).toBeInTheDocument();
    expect(rows('usage-cluster')).toHaveLength(13);
  });

  it('gives an auditor no link that leads nowhere', async () => {
    state.role = 'auditor';
    renderApp('/overview');
    expect(await screen.findByTestId('blocked')).toHaveTextContent('payments-integration-environment-eu');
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
