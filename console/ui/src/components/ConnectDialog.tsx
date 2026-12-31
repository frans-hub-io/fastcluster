import { useMe } from '@franshub/ui-shell';
import { Anchor, Button, Group, SegmentedControl, Stack, Text, Title } from '@mantine/core';
import { IconDownload } from '@tabler/icons-react';
import { useState, type ReactNode } from 'react';
import { Link } from 'react-router';
import { useInfo, useKubeconfig } from '../api/hooks';
import type { Cluster } from '../api/types';
import { managesRobots } from '../lib/access';
import { saveFile } from '../lib/download';
import { INSTALL_URL, PIPELINES_URL } from '../lib/links';
import { mcpConfig, type McpFlavor } from '../lib/mcpConfig';
import { fileCommands, kubeconfigCommand, loginCommand, pipelineSnippet, systemOf, type System } from '../lib/snippets';
import { CodeValue, CopyButton } from './Copy';
import { Dialog } from './Dialog';
import { QueryState } from './QueryState';

function Step({ title, children }: { title: string; children: ReactNode }) {
  return (
    <Stack gap="xs" component="section">
      <Title order={3} fz={16}>
        {title}
      </Title>
      {children}
    </Stack>
  );
}

function Docs({ href, children }: { href: string; children: ReactNode }) {
  return (
    <Anchor href={href} target="_blank" rel="noopener noreferrer" size="sm" className="fc-touch-link">
      {children} (opens in a new tab)
    </Anchor>
  );
}

function Computer({ cluster }: { cluster: Cluster }) {
  const kubeconfig = useKubeconfig(cluster.name);
  const [system, setSystem] = useState<System>(() => systemOf(window.navigator.userAgent));
  const file = `${cluster.name}.kubeconfig.yaml`;
  return (
    <>
      <Step title="1. Install the program fastcluster and sign in">
        <Text size="sm">Once for each computer. kubectl runs the program to get a credential that is valid for ten minutes.</Text>
        <Docs href={INSTALL_URL}>How to install it on macOS, Linux and Windows</Docs>
        <CodeValue value={loginCommand(window.location.origin)} label="Command to sign in" copyLabel="Copy command" testId="login-command" />
      </Step>
      <QueryState query={kubeconfig}>
        {() =>
          kubeconfig.data && (
            <Stack gap="lg" data-testid="kubeconfig-ready">
              <Step title="2. Add the cluster to kubectl">
                <Text size="sm">This changes your kubeconfig and selects the cluster. The commands are the same on every system.</Text>
                <CodeValue value={`${kubeconfigCommand(cluster.name)}\nkubectl get pods --all-namespaces`} label="Commands to add the cluster" copyLabel="Copy commands" testId="add-commands" />
              </Step>
              <Step title="Or use a file of its own">
                <Text size="sm">The file holds no secret. It works only for people and robots who may connect to this cluster.</Text>
                <Group gap="xs">
                  <Button variant="default" leftSection={<IconDownload size={16} />} onClick={() => saveFile(file, kubeconfig.data.kubeconfig)}>
                    Download file
                  </Button>
                  <CopyButton value={kubeconfig.data.kubeconfig} label="Copy kubeconfig" />
                </Group>
                <SegmentedControl
                  aria-label="Your system"
                  value={system}
                  onChange={(v) => setSystem(v === 'windows' ? 'windows' : 'unix')}
                  data={[
                    { value: 'unix', label: 'macOS, Linux' },
                    { value: 'windows', label: 'Windows' },
                  ]}
                  w={{ base: '100%', xs: 280 }}
                />
                <CodeValue value={fileCommands(system, file)} label="Commands to use the file" copyLabel="Copy commands" testId="kubeconfig-commands" />
                <Text size="sm" c="dimmed">
                  {system === 'windows' && 'In PowerShell. '}Change the folder if your browser saved the file elsewhere.
                </Text>
              </Step>
            </Stack>
          )
        }
      </QueryState>
    </>
  );
}

/** A robot reaches only the clusters that it owns; a personal token reaches what its owner may connect to. */
function whose(c: Cluster): string {
  if (c.ownerKind === 'Robot') return `a token of the robot ${c.owner}, which owns this cluster, or a personal token of a member of the team ${c.team ?? ''}`;
  if (c.ownerKind === 'Team') return `a personal token of a member of the team ${c.owner}. A robot reaches only clusters that it owns itself, and this one belongs to the team`;
  return 'a personal token of yours. A robot reaches only clusters that it owns itself, and this one is yours';
}

function Pipeline({ cluster }: { cluster: Cluster }) {
  const robots = managesRobots(useMe().me);
  return (
    <>
      <Step title="1. Store a token">
        <Text size="sm" data-testid="connect-robot">
          Nobody signs in in a pipeline. Set the variable FC_TOKEN from its secret store to {whose(cluster)}. The token needs clusters:connect.
        </Text>
        <Group gap="md">
          {cluster.ownerKind !== 'Robot' || !robots ? (
            <Anchor component={Link} to="/tokens" size="sm" className="fc-touch-link">
              Open Tokens
            </Anchor>
          ) : null}
          {robots && (
            <Anchor component={Link} to="/robots" size="sm" className="fc-touch-link">
              Open Robots
            </Anchor>
          )}
        </Group>
      </Step>
      <Step title="2. Run this in the job">
        <Text size="sm">The job needs the programs fastcluster and kubectl. It does not run fastcluster login.</Text>
        <CodeValue value={pipelineSnippet(window.location.origin, cluster.name)} label="Commands for a pipeline" copyLabel="Copy commands" testId="pipeline-commands" />
        <Docs href={PIPELINES_URL}>A pipeline that creates its own cluster</Docs>
        {!robots && (
          <Text size="sm" c="dimmed">
            For clusters that a pipeline makes itself, a lead of your team creates a robot and its token.
          </Text>
        )}
      </Step>
    </>
  );
}

function Agent({ cluster }: { cluster: Cluster }) {
  const info = useInfo();
  const [flavor, setFlavor] = useState<McpFlavor>('mcpServers');
  return (
    <>
      <Step title="1. Create a token for the agent">
        <Text size="sm">
          The agent acts for you with the permissions of the token. clusters:read lets it see {cluster.name}; clusters:connect gives it the kubeconfig. Give clusters:delete only to an agent that has to delete clusters.
        </Text>
        <Anchor component={Link} to="/tokens" size="sm" className="fc-touch-link">
          Open Tokens
        </Anchor>
      </Step>
      <Step title="2. Add the MCP server to the client">
        <SegmentedControl
          aria-label="Format"
          value={flavor}
          onChange={(v) => setFlavor(v === 'vscode' ? 'vscode' : 'mcpServers')}
          data={[
            { value: 'mcpServers', label: 'mcpServers' },
            { value: 'vscode', label: 'VS Code' },
          ]}
          w={{ base: '100%', xs: 280 }}
        />
        <CodeValue value={mcpConfig(window.location.origin, undefined, flavor)} label="MCP client configuration" copyLabel="Copy configuration" testId="mcp-config" />
        <Text size="sm" c="dimmed">
          Put your token in place of the placeholder, and keep the file out of Git.{info.data && !info.data.features.mcp && ' This console has MCP switched off.'}
        </Text>
      </Step>
      <Step title="Commands of the agent">
        <Text size="sm">To run kubectl, the agent needs the same two variables and commands as a pipeline.</Text>
      </Step>
    </>
  );
}

type Place = 'computer' | 'pipeline' | 'agent';

export function ConnectDialog({ cluster, onClose }: { cluster: Cluster; onClose: () => void }) {
  const [place, setPlace] = useState<Place>('computer');
  return (
    <Dialog title={`Connect to ${cluster.name}`} onClose={onClose}>
      <Stack gap="lg">
        <SegmentedControl
          aria-label="Where from"
          fullWidth
          value={place}
          onChange={(v) => setPlace(v)}
          data={[
            { value: 'computer', label: 'My computer' },
            { value: 'pipeline', label: 'Pipeline' },
            { value: 'agent', label: 'Agent' },
          ]}
        />
        {place === 'computer' && <Computer cluster={cluster} />}
        {place === 'pipeline' && <Pipeline cluster={cluster} />}
        {place === 'agent' && <Agent cluster={cluster} />}
      </Stack>
    </Dialog>
  );
}
