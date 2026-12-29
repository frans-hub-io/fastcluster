import { useEffect } from 'react';

/** Closes a dialog that shows a secret when the page is left, so the back-forward cache cannot bring it back. */
export function useCloseOnLeave(close: () => void): void {
  useEffect(() => {
    window.addEventListener('pagehide', close);
    return () => window.removeEventListener('pagehide', close);
  }, [close]);
}
