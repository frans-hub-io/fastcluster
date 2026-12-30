import { AppShellLayout, useMe, type CommandItem, type NavItem } from '@franshub/ui-shell';
import { Anchor } from '@mantine/core';
import { IconChartBar, IconGauge, IconInfoCircle, IconKey, IconListSearch, IconStack2 } from '@tabler/icons-react';
import { useMemo, type ReactNode } from 'react';
import { useLocation, useNavigate } from 'react-router';
import { useInfo } from './api/hooks';
import { ClusterMark } from './components/ClusterMark';
import { anywhere } from './lib/access';
import { DOCS_URL } from './lib/links';

function Footer() {
  const info = useInfo();
  return (
    <footer className="fc-footer">
      {info.data ? `FastCluster ${info.data.version} · ` : ''}
      <Anchor href={DOCS_URL} target="_blank" rel="noopener noreferrer" size="xs" underline="always" className="fc-touch-link">
        Documentation
      </Anchor>
    </footer>
  );
}

export function Shell({ children }: { children: ReactNode }) {
  const navigate = useNavigate();
  const path = useLocation().pathname;
  const { me } = useMe();
  const canCreate = anywhere(me, 'clusters:create');

  const navItems = useMemo<NavItem[]>(
    () => [
      { label: 'Overview', href: '/overview', permission: 'usage:read', icon: <IconGauge size={18} />, active: path === '/overview' },
      ...(anywhere(me, 'clusters:read') ? [
      { label: 'Clusters', href: '/', icon: <IconStack2 size={18} />, active: path === '/' || path === '/new' || path.startsWith('/clusters/') },
      { label: 'Usage', href: '/usage', icon: <IconChartBar size={18} />, active: path === '/usage' }] : []),
      ...(anywhere(me, 'tokens:read') ? [{ label: 'Tokens', href: '/tokens', icon: <IconKey size={18} />, active: path === '/tokens' }] : []),
      { label: 'Audit', href: '/audit', permission: 'audit:read', icon: <IconListSearch size={18} />, active: path === '/audit' },
      { label: 'About', href: '/about', icon: <IconInfoCircle size={18} />, active: path === '/about' },
    ],
    [path, me],
  );

  const commands = useMemo<CommandItem[]>(
    () => (canCreate ? [{ id: 'new', label: 'New cluster', group: 'Actions', keywords: ['create'], onSelect: () => void navigate('/new') }] : []),
    [canCreate, navigate],
  );

  return (
    <AppShellLayout productName="FastCluster" logo={<ClusterMark />} navItems={navItems} commands={commands} onNavigate={(href) => void navigate(href)}>
      {children}
      <Footer />
    </AppShellLayout>
  );
}
