import { test, expect } from '../lib/guard';
import { openPage, scanPage } from '../lib/design';
import type { Page } from '@playwright/test';

const project = '/v1/control-panel/tenants/1/projects/1';
const isPhone = (info: { project: { name: string } }) => info.project.name.endsWith('phone');

// Reads a token and a property color in the same rgb() form, so they compare by value.
async function tokenAndColor(page: Page, selector: string, prop: string, token: string) {
  return page.evaluate(
    ({ selector, prop, token }) => {
      const value = getComputedStyle(document.documentElement).getPropertyValue(token).trim();
      if (value === '') throw new Error(`token ${token} is empty`);
      const probe = document.createElement('span');
      probe.style.color = value;
      document.body.append(probe);
      const want = getComputedStyle(probe).color;
      probe.remove();
      const got = getComputedStyle(document.querySelector(selector)!).getPropertyValue(prop);
      return { got, want };
    },
    { selector, prop, token },
  );
}

test.describe('error fragments', () => {
  test.use({ storageState: '.auth/admin.json' });

  test('should style an htmx form error like a full page @fragments', async ({ page }, info) => {
    await openPage(page, '/v1/control-panel/tenants/new');
    await page.locator('input[name=tenant_name]').fill(' ');
    await page.locator('input[name=project_name]').fill(' ');

    await page.locator('form[hx-post] button[type=submit]').click();
    await page.locator('#signup-result [role="alert"]').waitFor();

    const { got, want } = await tokenAndColor(page, '#signup-result [role="alert"]', 'border-left-color', '--error');
    expect(got).toBe(want);
    expect(await scanPage(page, { phone: isPhone(info), within: '#signup-result' })).toEqual([]);
  });
});

test.describe('dialog fragments', () => {
  test.use({ storageState: '.auth/owner.json' });

  test('should style an htmx dialog and its error like a full page @fragments', async ({ page }, info) => {
    await openPage(page, `${project}/players`);
    await page.locator('button[hx-target="#modal-root"]').first().click();
    const dialog = page.locator('#modal-root dialog[open]');
    await dialog.waitFor();
    await dialog.locator('form').evaluate((f) => ((f as HTMLFormElement).noValidate = true));
    await dialog.locator('input[name=email]').fill('nope');

    await dialog.locator('button[type=submit]').click();
    await dialog.locator('[role="alert"]').waitFor();

    const { got, want } = await tokenAndColor(page, '#modal-root [role="alert"]', 'border-left-color', '--error');
    expect(got).toBe(want);
    expect(await scanPage(page, { phone: isPhone(info), within: '#modal-root' })).toEqual([]);
  });
});

test.describe('api key features dialog', () => {
  test.use({ storageState: '.auth/owner.json' });

  test('should style the api key features dialog like a full page @fragments', async ({ page }, info) => {
    await openPage(page, '/v1/control-panel/tenants/1/api-keys');

    await page.getByRole('button', { name: 'Manage features' }).first().click();
    await page.locator('#modal-root dialog[open]').waitFor();

    expect(await scanPage(page, { phone: isPhone(info), within: '#modal-root' })).toEqual([]);
  });
});

test.describe('flash fragments', () => {
  test.use({ storageState: '.auth/admin.json' });

  test('should style a success flash after a save like a full page @fragments', async ({ page }, info) => {
    // Blank fields clear the API override, so saving on tenant 2 keeps tenant 1 screenshots the same.
    await openPage(page, '/v1/control-panel/tenants/2/rate-limits');
    await page.locator('form[action$="/rate-limits/api"] input[name=rate]').fill('');
    await page.locator('form[action$="/rate-limits/api"] input[name=burst]').fill('');

    await page.locator('form[action$="/rate-limits/api"] button[type=submit]').click();
    await page.locator('.flash-success').waitFor();

    const { got, want } = await tokenAndColor(page, '.flash-success', 'border-left-color', '--success');
    expect(got).toBe(want);
    expect(await scanPage(page, { phone: isPhone(info), within: '.flash-success' })).toEqual([]);
  });
});

test.describe('table refresh fragments', () => {
  test.use({ storageState: '.auth/owner.json' });

  for (const name of ['allocations', 'matchmaker']) {
    test(`should style the refreshed ${name} table like a full page @fragments`, async ({ page }, info) => {
      await openPage(page, `${project}/${name}`);

      // The page's own poll is <section class="card" hx-get=".../{name}/table" hx-swap="innerHTML"> and swaps into itself.
      // The allocations page renders that section only when a fleet backend is set; this stack has none, so use its last card.
      const polled = `main section.card[hx-get*="/${name}/table"]`;
      const card = (await page.locator(polled).count()) > 0 ? polled : 'main section.card:last-of-type';
      await page.evaluate((card) => {
        const stale = document.createElement('i');
        stale.setAttribute('data-stale', '');
        document.querySelector(card)!.prepend(stale);
      }, card);

      const response = page.waitForResponse((r) => r.request().headers()['x-fragment-test'] === '1' && new URL(r.url()).pathname === `${project}/${name}/table`);
      await page.evaluate(
        ({ url, card }) => (window as any).htmx.ajax('GET', url, { target: card, swap: 'innerHTML', headers: { 'X-Fragment-Test': '1' } }),
        { url: `${project}/${name}/table`, card },
      );
      expect((await response).status()).toBe(200);
      await expect(page.locator(`${card} [data-stale]`)).toHaveCount(0);
      await page.locator(`${card} :is(table, .empty-state)`).first().waitFor();

      expect(await scanPage(page, { phone: isPhone(info), within: card })).toEqual([]);
    });
  }
});

test.describe('reduced motion', () => {
  test.use({ storageState: '.auth/owner.json', reducedMotion: 'reduce' });

  test('should not animate swapped content @fragments', async ({ page }) => {
    await openPage(page, `${project}/players`);
    await page.locator('button[hx-target="#modal-root"]').first().click();
    await page.locator('#modal-root dialog[open]').waitFor();

    const animated = await page.evaluate(() => {
      const bad: string[] = [];
      for (const el of document.querySelectorAll('#modal-root, #modal-root *, main *')) {
        const cs = getComputedStyle(el);
        if (cs.transitionDuration.split(',').some((d) => parseFloat(d) > 0)) bad.push(`${el.tagName.toLowerCase()}.${el.className} ${cs.transitionDuration}`);
      }
      return [...new Set(bad)].slice(0, 5);
    });

    expect(animated).toEqual([]);
  });
});

// No htmx indicator test: the control panel sets includeIndicatorStyles to false and no
// template uses hx-indicator, so there is no loading indicator to check.
