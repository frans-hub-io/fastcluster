import '@testing-library/jest-dom/vitest';
import { cleanup, configure } from '@testing-library/react';
import { afterAll, afterEach, beforeAll } from 'vitest';
import { installMeAdapter } from '../lib/meAdapter';
import { resetMockState } from '../mocks/handlers';
import { server } from '../mocks/node';

class ResizeObserverStub {
  observe(): void {}
  unobserve(): void {}
  disconnect(): void {}
}

const g = globalThis as Record<string, unknown>;
g.ResizeObserver ??= ResizeObserverStub;

const w = window as Partial<Window>;
if (typeof w.matchMedia !== 'function') {
  window.matchMedia = (query: string) =>
    ({
    matches: false,
    media: query,
    onchange: null,
    addEventListener: () => undefined,
    removeEventListener: () => undefined,
    dispatchEvent: () => false,
    }) as unknown as MediaQueryList;
}

configure({ asyncUtilTimeout: 5000 });

if (!('fonts' in document)) {
  Object.defineProperty(document, 'fonts', { value: { addEventListener: () => undefined, removeEventListener: () => undefined, ready: Promise.resolve() } });
}

const proto = Element.prototype as Partial<Element>;
proto.scrollIntoView ??= () => undefined;

let restore = () => {};
beforeAll(() => {
  server.listen({ onUnhandledFrame: 'error' });
  const patched = globalThis.fetch;
  const absolute: typeof fetch = (input, init) => patched(typeof input === 'string' && input.startsWith('/') ? new URL(input, window.location.origin) : input, init);
  globalThis.fetch = absolute;
  restore = installMeAdapter();
});
afterEach(() => {
  cleanup();
  server.resetHandlers();
  resetMockState();
  window.localStorage.clear();
});
afterAll(() => {
  restore();
  server.close();
});
