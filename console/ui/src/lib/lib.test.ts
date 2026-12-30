import { describe, expect, it } from 'vitest';
import { after, blockers, bytesText, severity } from './budget';
import { anywhere } from './access';
import { formatRelative, ownerText } from './format';
import { mcpConfig } from './mcpConfig';
import { clusterNameError, tokenDescriptionError, tokenNameError } from './names';
import { FAST_MS, phaseOf, pollInterval, SLOW_MS } from './phase';
import { parseMilli, percent } from './quantity';

describe('quantity', () => {
  it('reads Kubernetes quantities', () => {
    expect(parseMilli('2')).toBe(2000n);
    expect(parseMilli('750m')).toBe(750n);
    expect(parseMilli('1.5Gi')).toBe(1610612736000n);
    expect(parseMilli('2k')).toBe(2_000_000n);
    expect(parseMilli('1e3')).toBe(1_000_000n);
    expect(parseMilli('100u')).toBe(1n);
    for (const bad of ['', 'x', '-1', '1Xi', '.', '1e99']) expect(parseMilli(bad)).toBeNull();
  });
  it('computes the share used', () => {
    expect(percent('1536Mi', '4Gi')).toBe(37.5);
    expect(percent('9', 30)).toBe(30);
    expect(percent('5', '2')).toBe(100);
    expect(percent(null, '2')).toBeNull();
    expect(percent('1', '0')).toBeNull();
  });
});

describe('names', () => {
  it('checks cluster and token names', () => {
    expect(clusterNameError('a')).toBeNull();
    expect(clusterNameError('web-1')).toBeNull();
    for (const bad of ['', '-a', 'a--b', 'a-', 'A', 'a_b', 'x'.repeat(41)]) expect(clusterNameError(bad)).not.toBeNull();
    expect(clusterNameError('kube-system')).toMatch(/-system/);
    expect(tokenNameError('CI agent@build.1')).toBeNull();
    expect(tokenNameError('a/b')).not.toBeNull();
    expect(tokenDescriptionError('fine')).toBeNull();
    expect(tokenDescriptionError('a\u0007b')).not.toBeNull();
    expect(tokenDescriptionError('é'.repeat(300))).not.toBeNull();
  });
});

describe('budget, phase, config, me', () => {
  it('names every resource that does not fit', () => {
    const profile = { name: 'p', description: '', budget: { cpu: '2', memory: '4Gi', storage: '10Gi', pods: 1 }, maxAge: '1d', versions: [], podSecurity: 'baseline', storageClasses: [], volumes: 'Delete' as const };
    expect(blockers(profile, { clusters: 1, cpu: '2000m', memory: '4096Mi', storage: '10Gi' })).toEqual([]);
    const little = { clusters: 0, cpu: '1', memory: '1Gi', storage: '1Gi' };
    expect(blockers(profile, little)).toHaveLength(4);
    expect(blockers(profile, little, 'payments')[1]).toBe('Needs 2 CPU; the team payments has 1 left.');
    const granted = { clusters: 1, cpu: '500m', memory: '1Gi', storage: '0' };
    expect(after({ limit: { clusters: 2, cpu: '3', memory: '4Gi', storage: '10Gi' }, granted }, profile).map((r) => [r.before, r.after])).toEqual([
      ['1', '0'],
      ['2500m', '500m'],
      ['3Gi', 'exceeded'],
      ['10Gi', '0'],
    ]);
    expect(bytesText(1536n * 1024n * 1024n * 1000n)).toBe('1536Mi');
    expect([79.9, 80, 94.9, 95].map(severity)).toEqual(['ok', 'warning', 'warning', 'critical']);
  });
  it('finds a permission held in one team only', () => {
    const me = { name: 'a', kind: 'user' as const, authMethod: 'session' as const, roles: [], permissions: { global: ['a:b'], scopes: { x: ['c:d'] }, allScopes: [] } };
    expect(['a:b', 'c:d', 'e:f'].map((p) => anywhere(me, p))).toEqual([true, true, false]);
    expect(anywhere(null, 'a:b')).toBe(false);
  });
  it('polls faster while a cluster changes', () => {
    expect(phaseOf({ deleting: true, phase: 'Ready' })).toBe('Deleting');
    expect(phaseOf({ deleting: false, phase: null })).toBe('Pending');
    expect(pollInterval([{ deleting: false, phase: 'Ready' }])).toBe(SLOW_MS);
    expect(pollInterval([{ deleting: false, phase: 'Provisioning' }])).toBe(FAST_MS);
  });
  it('writes the MCP configuration for the page origin', () => {
    expect(JSON.parse(mcpConfig('https://console.example.com'))).toEqual({
      mcpServers: { fastcluster: { type: 'http', url: 'https://console.example.com/mcp', headers: { Authorization: 'Bearer <your token>' } } },
    });
    expect(mcpConfig('https://console.example.com', 'fc_x', 'vscode')).toContain('"servers"');
  });
  it('formats relative times', () => {
    expect(formatRelative('2026-01-01T03:00:00Z', Date.parse('2026-01-01T00:00:00Z'))).toMatch(/3 hr/);
    expect(formatRelative(null)).toBe('—');
    expect(ownerText({ owner: 'anna', ownerKind: 'User' })).toBe('anna');
    expect(ownerText({ owner: 'payments', ownerKind: 'Team' })).toBe('payments (team)');
  });
});
