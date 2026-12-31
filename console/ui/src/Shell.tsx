import { AppShellLayout, useMe, type CommandItem, type NavItem } from '@franshub/ui-shell';
import { Alert, Anchor } from '@mantine/core';
import { IconChartBar, IconGauge, IconInfoCircle, IconKey, IconListSearch, IconRobot, IconStack2, IconTag, IconUsers } from '@tabler/icons-react';
import { useMemo, type ReactNode } from 'react';
import { useLocation, useNavigate } from 'react-router';
import { useInfo } from './api/hooks';
import { anywhere, managesNames, managesPeople, managesRobots } from './lib/access';
import { Contact } from './components/Support';
import { DOCS_URL } from './lib/links';

function Footer() {
  const info = useInfo();
  return (
    <footer className="fc-footer">
      <Contact support={info.data?.support} size="xs" />
      {info.data ? `FastCluster ${info.data.version} · ` : ''}
      <Anchor href={DOCS_URL} target="_blank" rel="noopener noreferrer" size="xs" underline="always" className="fc-touch-link">
        Documentation
      </Anchor>
    </footer>
  );
}

/** Everybody sees it on every page, because clusters go long before the time that their page and their profile name. */
function Rehearsal() {
  const minutes = useInfo().data?.lifetimeHourMinutes ?? 60;
  if (minutes >= 60) return null;
  return (
    <Alert color="yellow" title="This installation rehearses the end of clusters" role="alert" mb="md" data-testid="rehearsal">
      An hour of every lifetime lasts {minutes} min. Clusters are deleted with their data long before the time that was chosen for them. Keep nothing here that you need.
    </Alert>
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
      ...(managesRobots(me) ? [{ label: 'Robots', href: '/robots', icon: <IconRobot size={18} />, active: path === '/robots' }] : []),
      ...(managesPeople(me) ? [{ label: 'People', href: '/people', icon: <IconUsers size={18} />, active: path.startsWith('/people') }] : []),
      ...(managesNames(me) ? [{ label: 'Reserved names', href: '/names', icon: <IconTag size={18} />, active: path === '/names' }] : []),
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
    <AppShellLayout productName="FastCluster" navItems={navItems} commands={commands} onNavigate={(href) => void navigate(href)}>
      <Rehearsal />
      {children}
      <Footer />
    </AppShellLayout>
  );
}
