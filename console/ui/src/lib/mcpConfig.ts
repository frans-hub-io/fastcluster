export type McpFlavor = 'mcpServers' | 'vscode';

export const TOKEN_PLACEHOLDER = '<your token>';

export function mcpUrl(origin: string): string {
  return `${origin}/mcp`;
}

export function mcpConfig(origin: string, token: string = TOKEN_PLACEHOLDER, flavor: McpFlavor = 'mcpServers'): string {
  const server = { type: 'http', url: mcpUrl(origin), headers: { Authorization: `Bearer ${token}` } };
  const key = flavor === 'vscode' ? 'servers' : 'mcpServers';
  return JSON.stringify({ [key]: { fastcluster: server } }, null, 2);
}
