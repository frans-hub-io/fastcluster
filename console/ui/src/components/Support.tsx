import { Anchor, Text } from '@mantine/core';
import type { ReactNode } from 'react';
import { useInfo } from '../api/hooks';
import type { SupportContact } from '../api/types';

/** The configured contact. Without one there is nothing to show. */
export function Contact({ support, size = 'sm' }: { support: SupportContact | undefined; size?: 'xs' | 'sm' }) {
  if (!support?.text && !support?.url) return null;
  const mail = support.url?.startsWith('mailto:');
  return (
    <Text size={size} component="div" className="fc-break" data-testid="support">
      {support.text}
      {support.text && support.url && ' '}
      {support.url && (
        <Anchor href={support.url} {...(mail ? {} : { target: '_blank', rel: 'noopener noreferrer' })} size={size} className="fc-touch-link">
          {mail ? support.url.slice(7).split('?')[0] : `${support.text ? 'Get help' : support.url} (opens in a new tab)`}
        </Anchor>
      )}
    </Text>
  );
}

/** Every place that sends somebody to an administrator says whom to ask. */
export function AskAdministrator({ children = 'Ask your administrator.' }: { children?: ReactNode }) {
  const info = useInfo();
  return (
    <div data-testid="ask-administrator">
      <Text size="sm" component="div">
        {children}
      </Text>
      <Contact support={info.data?.support} />
    </div>
  );
}
