import { ActionIcon, Menu } from '@mantine/core';
import { notifications } from '@mantine/notifications';
import { IconClockCheck, IconCopy, IconCopyPlus, IconDots, IconKey, IconLink } from '@tabler/icons-react';
import { Link } from 'react-router';
import { errorMessage } from '../api/client';
import { useKeepCluster } from '../api/hooks';
import type { Cluster } from '../api/types';
import { useAnywhere } from '../lib/access';
import { formatDateTime } from '../lib/format';
import { againPath } from '../lib/links';
import { kubeconfigCommand } from '../lib/snippets';

async function copy(value: string, what: string) {
  try {
    await navigator.clipboard.writeText(value);
    notifications.show({ message: `Copied: ${what}`, color: 'green' });
  } catch {
    notifications.show({ message: 'The browser did not allow to copy. Open the cluster and select the text.', color: 'red' });
  }
}

/** The everyday actions of one cluster, without opening its page. */
export function ClusterMenu({ cluster }: { cluster: Cluster }) {
  const keep = useKeepCluster(cluster.name);
  const canCreate = useAnywhere('clusters:create');
  const path = `/clusters/${encodeURIComponent(cluster.name)}`;
  const again = canCreate ? againPath(cluster) : null;
  const keepIt = () =>
    keep.mutate(undefined, {
      onSuccess: (c) => notifications.show({ message: `${c.name} is kept${c.expiresAt ? `. It now ends ${formatDateTime(c.expiresAt)}` : ''}.`, color: 'green' }),
      onError: (e) => notifications.show({ title: `${cluster.name} is not kept`, message: errorMessage(e), color: 'red' }),
    });
  const { kubeconfig } = cluster.actions;
  const keepable = cluster.actions.keep && Boolean(cluster.idleTimeout);
  if (!kubeconfig && !keepable && !cluster.endpoint && !again) return null;
  return (
    <Menu position="bottom-end" width={270} withInitialFocusPlaceholder={false} portalProps={{ target: '#main' }}>
      <Menu.Target>
        <ActionIcon variant="subtle" color="gray" size={44} aria-label={`Actions of ${cluster.name}`}>
          <IconDots size={18} />
        </ActionIcon>
      </Menu.Target>
      <Menu.Dropdown>
        {kubeconfig && (
          <Menu.Item leftSection={<IconKey size={16} />} component={Link} to={`${path}?connect=1`}>
            Connect
          </Menu.Item>
        )}
        {kubeconfig && (
          <Menu.Item leftSection={<IconCopy size={16} />} onClick={() => void copy(kubeconfigCommand(cluster.name), kubeconfigCommand(cluster.name))}>
            Copy kubeconfig command
          </Menu.Item>
        )}
        {cluster.endpoint && (
          <Menu.Item leftSection={<IconLink size={16} />} onClick={() => void copy(cluster.endpoint ?? '', cluster.endpoint ?? '')}>
            Copy API endpoint
          </Menu.Item>
        )}
        {keepable && (
          <Menu.Item leftSection={<IconClockCheck size={16} />} onClick={keepIt}>
            Keep
          </Menu.Item>
        )}
        {again && (
          <Menu.Item leftSection={<IconCopyPlus size={16} />} component={Link} to={again}>
            Create another like this
          </Menu.Item>
        )}
      </Menu.Dropdown>
    </Menu>
  );
}
