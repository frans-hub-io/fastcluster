import { describe, expect, it } from 'vitest';
import { blockers } from './budget';
import { formatRelative } from './format';
import { mcpConfig } from './mcpConfig';
import { toShellMe } from './meAdapter';
import { clusterNameError, tokenDescriptionError, tokenNameError } from './names';
import { FAST_MS, phaseOf, pollInterval, SLOW_MS } from './phase';
import { parseMilli, percent } from './quantity';
import { expiryFor, extensionError, ttlError, ttlSeconds } from './ttl';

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

describe('ttl', () => {
  it('follows the server rules', () => {
    expect(ttlSeconds('8h')).toBe(28_800);
    expect(ttlSeconds('7d')).toBe(604_800);
    for (const bad of ['0h', '08h', '1m', '1.5d', 'd', '']) expect(ttlSeconds(bad)).toBeNull();
    expect(ttlError('8d', '7d')).toBe('At most 7d.');
    expect(ttlError('168h', '7d')).toBeNull();
  });
  it('requires a later end for an extension', () => {
    const now = Date.parse('2026-01-02T00:00:00Z');
    const cluster = { createdAt: '2026-01-01T00:00:00Z', ttl: '2d', maxTtl: '7d' };
    expect(extensionError(cluster, '3d', now)).toBeNull();
    expect(extensionError(cluster, '1d', now)).toMatch(/later/);
    expect(extensionError(cluster, '8d', now)).toBe('At most 7d.');
    expect(expiryFor(cluster.createdAt, '1d')?.toISOString()).toBe('2026-01-02T00:00:00.000Z');
    expect(expiryFor(null, '1d')).toBeNull();
  });
});

describe('names', () => {
  it('checks cluster and token names', () => {
    expect(clusterNameError('a')).toBeNull();
    expect(clusterNameError('web-1')).toBeNull();
    for (const bad of ['', '-a', 'a-', 'A', 'a_b', 'x'.repeat(41)]) expect(clusterNameError(bad)).not.toBeNull();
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
    const profile = { name: 'p', description: '', budget: { cpu: '2', memory: '4Gi', storage: '10Gi', pods: 1 }, maxTtl: '1d', defaultTtl: '1d', versions: [], podSecurity: 'baseline' };
    expect(blockers(profile, { remaining: { clusters: 1, cpu: '2000m', memory: '4096Mi', storage: '10Gi' } })).toEqual([]);
    expect(blockers(profile, { remaining: { clusters: 0, cpu: '1', memory: '1Gi', storage: '1Gi' } })).toHaveLength(4);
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
  it('translates the console caller for the shell', () => {
    expect(toShellMe({ name: 'a', authMethod: 'browser', permissions: ['x'] })).toMatchObject({ kind: 'user', authMethod: 'session', permissions: { global: ['x'] } });
    expect(toShellMe({ authMethod: 'managedToken', permissions: [] })).toMatchObject({ kind: 'apiToken' });
    expect(toShellMe({ permissions: { global: [] } })).toEqual({ permissions: { global: [] } });
  });
  it('formats relative times', () => {
    expect(formatRelative('2026-01-01T03:00:00Z', Date.parse('2026-01-01T00:00:00Z'))).toMatch(/3 hr/);
    expect(formatRelative(null)).toBe('—');
  });
});
