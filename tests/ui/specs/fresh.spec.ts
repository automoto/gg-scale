import type { Page } from '@playwright/test';
import { test, expect } from '../lib/guard';
import { scanPage, snap } from '../lib/design';

// Runs against an empty database: /setup is only reachable before the first user exists.
// A redirect to the login page must fail the test, so check the path and the heading first.
async function openSetup(page: Page) {
  const response = await page.goto('/v1/control-panel/setup');
  expect(response?.status()).toBeLessThan(400);
  expect(new URL(page.url()).pathname.replace(/\/$/, '')).toBe('/v1/control-panel/setup');
  await expect(page.getByRole('heading', { name: 'Set up GG Scale' })).toBeVisible();
}

test('should match design rules on setup @design', async ({ page }) => {
  await openSetup(page);

  const problems = await scanPage(page, { phone: false });

  expect(problems).toEqual([]);
});

test('should match setup @visual', async ({ page }) => {
  await openSetup(page);
  await snap(page, 'setup');
});
