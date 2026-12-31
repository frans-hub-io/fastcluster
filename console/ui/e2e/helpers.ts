import AxeBuilder from '@axe-core/playwright';
import type { Page } from '@playwright/test';
import path from 'node:path';
import { expect } from './console-guard';

const SHOTS = process.env.FASTCLUSTER_E2E_SHOTS;

async function settled(page: Page): Promise<void> {
  await page.waitForFunction(() => document.getAnimations().every((a) => a.playState !== 'running' || a.effect?.getTiming().iterations === Infinity));
}

export async function setTheme(page: Page, theme: 'dark' | 'light'): Promise<void> {
  await page.addInitScript((t) => window.localStorage.setItem('franshub-color-scheme', t), theme);
}

/** No axe violations, no sideways page scroll and, on phones, no small touch target. */
export async function check(page: Page, label: string): Promise<void> {
  await settled(page);
  const result = await new AxeBuilder({ page }).withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa', 'best-practice']).analyze();
  expect(
    result.violations.map((v) => `${v.id}: ${v.nodes.slice(0, 3).map((n) => n.target.join(' ')).join(' | ')}`),
    `axe on ${label}`,
  ).toEqual([]);
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
  expect(overflow, `sideways scroll on ${label}`).toBeLessThanOrEqual(0);
  if ((page.viewportSize()?.width ?? 0) < 500) {
    const small = await page.evaluate(() => {
      const scope = document.querySelector('[role="dialog"]') ?? document.body;
      return [...scope.querySelectorAll<HTMLElement>('a[href], button, input, select, summary')]
        .map((el) => {
          const target = el.matches('input[type="checkbox"]') ? (el.closest<HTMLElement>('.mantine-Checkbox-root') ?? el) : el;
          const r = target.getBoundingClientRect();
          const style = window.getComputedStyle(el);
          // The shell header widens its 36 px controls with a pseudo-element, which a box measurement cannot see.
          const hidden = el.closest('header') !== null || r.width <= 1 || r.height <= 1 || style.visibility === 'hidden' || style.opacity === '0' || el.tabIndex < 0 || el.closest('[aria-hidden="true"]') !== null;
          return !hidden && (r.height < 43.5 || r.width < 43.5) ? `${el.outerHTML.slice(0, 90)} ${String(Math.round(r.width))}x${String(Math.round(r.height))}` : null;
        })
        .filter((x) => x !== null);
    });
    expect(small, `small touch targets on ${label}`).toEqual([]);
  }
}

export async function shot(page: Page, name: string): Promise<void> {
  if (!SHOTS) return;
  await settled(page);
  const width = String(page.viewportSize()?.width ?? 0);
  const theme = (await page.locator('html').getAttribute('data-mantine-color-scheme')) ?? 'dark';
  const dialog = (await page.getByRole('dialog').or(page.getByRole('menu')).count()) > 0;
  await page.evaluate(() => window.scrollTo(0, 0));
  await page.screenshot({ path: path.join(SHOTS, `${name}-${width}-${theme}.png`), fullPage: !dialog });
}

export async function visit(page: Page, url: string): Promise<void> {
  await page.goto(url);
  await expect(page.getByRole('heading', { level: 1 })).toBeVisible();
  await expect(page.getByRole('status')).toHaveCount(0);
}
