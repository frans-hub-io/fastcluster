import { Modal } from '@mantine/core';
import { useMediaQuery } from '@mantine/hooks';
import type { ReactNode } from 'react';

/**
 * A modal that is full screen on phones. Mount it only while open, so its state goes with it. The title bar is a
 * `div`: a second `header` element reads as another page banner.
 */
export function Dialog({ title, onClose, locked = false, children }: { title: string; onClose: () => void; locked?: boolean; children: ReactNode }) {
  const phone = useMediaQuery('(max-width: 36em)', undefined, { getInitialValueInEffect: false });
  return (
    <Modal.Root opened onClose={onClose} size="lg" radius="lg" fullScreen={phone} closeOnClickOutside={!locked} closeOnEscape={!locked} transitionProps={{ duration: 0 }}>
      <Modal.Overlay backgroundOpacity={0.6} />
      <Modal.Content>
        <Modal.Header component="div">
          <Modal.Title>{title}</Modal.Title>
          {!locked && <Modal.CloseButton aria-label="Close" />}
        </Modal.Header>
        <Modal.Body>{children}</Modal.Body>
      </Modal.Content>
    </Modal.Root>
  );
}
