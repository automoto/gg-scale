import { test, expect } from '../lib/guard';
import { pages } from '../lib/pages';

for (const role of ['anon', 'owner', 'admin', 'player'] as const) {
  test.describe(role, () => {
    if (role !== 'anon') test.use({ storageState: `.auth/${role}.json` });

    for (const p of pages.filter((p) => p.role === role)) {
      test(`should load ${p.name} with no CSP errors @smoke`, async ({ page }) => {
        const response = await page.goto(p.path);

        expect(response?.status()).toBe(p.status ?? 200);
        await expect(page.locator('html[data-theme="dark"]')).toHaveCount(1);
        await expect(page.locator('meta[name="color-scheme"][content="dark"]')).toHaveCount(1);
      });
    }
  });
}
