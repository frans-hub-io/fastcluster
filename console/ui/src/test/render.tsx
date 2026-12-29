import { render } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { beforeAll } from 'vitest';
import { App } from '../App';

const pages = import.meta.glob(['../pages/*.tsx', '!../pages/*.test.tsx']);
beforeAll(async () => {
  await Promise.all(Object.values(pages).map((load) => load()));
}, 120_000);

/** The whole application at `route`, with the real providers. */
export function renderApp(route: string) {
  window.history.pushState({}, '', route);
  return { user: userEvent.setup(), ...render(<App />) };
}
