import type { Page, TestInfo } from '@playwright/test';
import { test, expect } from '../lib/guard';

const cp = '/v1/control-panel';
const tenant = `${cp}/tenants/2`;
const pl = '/v1/players/account';
// Matches the path with an optional trailing slash and query (redirects add ?flash=...).
const at = (path: string) => new RegExp(`${path}/?(\\?.*)?$`);
const isPhone = (info: TestInfo) => info.project.name.endsWith('phone');
// Desktop and phone run in parallel against the same database, so each creates its own rows.
const unique = (info: TestInfo, base: string) => `${base}-${info.project.name}-${Date.now()}`;

// The sidebar shows on desktop and the Menu drawer on phone; both hold the same links.
async function nav(page: Page, info: TestInfo) {
  if (!isPhone(info)) return page.locator('.sidebar');
  await page.locator('.nav-drawer > summary').click();
  return page.locator('.nav-drawer');
}

// The first Game Project of tenant 2 (its ID is not fixed by the seed).
async function firstProject(page: Page) {
  await page.goto(`${tenant}/projects`);
  const link = page.locator('main a[href*="/projects/"]:not([href$="/new"])').first();
  await expect(link, 'tenant 2 has a Game Project').toBeVisible();
  const href = (await link.getAttribute('href')) ?? '';
  const match = href.match(/^(.*\/projects\/\d+)/);
  expect(match, `project link ${href}`).not.toBeNull();
  return match![1];
}

// The sign-in limit is 10 posts per minute for all tests (one IP); auth.setup.ts has the count. Of the flows,
// only these two sign in through a form, on desktop only. Every other flow uses the saved sessions.
test.describe('control panel sign in', () => {
  test('should sign in and sign out of the control panel @smoke', async ({ page }, info) => {
    test.skip(isPhone(info), 'sign-in limit: desktop only');
    await page.goto(`${cp}/login`);
    await page.locator('input[name=email]').fill('owner-2@demo.ggscale');
    await page.locator('input[name=password]').fill('Password123!');
    await page.locator(`form[action="${cp}/login"] button[type=submit]`).click();
    await expect(page).toHaveURL(at(`${cp}`));

    await (await nav(page, info)).getByRole('button', { name: 'Sign out' }).click();

    await expect(page).toHaveURL(new RegExp(`${cp}/login`));
    await expect(page.getByRole('heading', { name: 'GG Scale Control panel' })).toBeVisible();
  });
});

test.describe('owner of tenant 2', () => {
  test.use({ storageState: '.auth/owner2.json' });

  test('should create a Game Project and list it @smoke', async ({ page }, info) => {
    const name = unique(info, 'smoke-project');
    await page.goto(`${tenant}/projects/new`);
    await page.locator('input[name=name]').fill(name);

    await page.getByRole('button', { name: 'Create Game Project' }).click();

    await expect(page).toHaveURL(at(`${tenant}/projects`));
    await expect(page.locator('main').getByText(name)).toBeVisible();
  });

  test('should create an API key, show it once, then revoke it @smoke', async ({ page }, info) => {
    const label = unique(info, 'smoke-key');
    await page.goto(`${tenant}/api-keys/new`);
    await page.locator('input[name=label]').fill(label);

    await page.getByRole('button', { name: 'Create API key' }).click();

    await expect(page.getByText('Store this API key now')).toBeVisible();
    await expect(page.locator('main dd code')).not.toBeEmpty();
    await page.getByRole('button', { name: 'Copy' }).click();
    await expect(page.getByRole('button', { name: 'Copied' })).toBeVisible();
    await page.goto(`${tenant}/api-keys`);
    await expect(page.getByText('Store this API key now')).toHaveCount(0);
    const row = page.locator('tr', { hasText: label });
    await expect(row.locator('td[data-label=Status]')).toHaveText('Active');

    page.once('dialog', (d) => d.accept());
    await row.getByRole('button', { name: 'Revoke' }).click();

    await expect(page.locator('tr', { hasText: label }).locator('td[data-label=Status]')).toHaveText('Revoked');
  });

  test('should invite a team member and list the invite as pending @smoke', async ({ page }, info) => {
    const email = `${unique(info, 'smoke-invite')}@example.test`;
    await page.goto(`${tenant}/team/invite`);
    await page.locator('input[name=email]').fill(email);

    await page.getByRole('button', { name: /Send invite/ }).click();

    await expect(page).toHaveURL(at(`${tenant}/team`));
    await expect(page.locator('section.card', { hasText: 'Pending invites' }).locator('tr', { hasText: email })).toBeVisible();
  });

  test('should invite a player and send the invite email @smoke', async ({ page, request }, info) => {
    const project = await firstProject(page);
    await page.goto(`${project}/players/invite`);
    const email = `${unique(info, 'smoke-player')}@example.test`;
    await page.locator('input[name=email]').fill(email);

    await page.getByRole('button', { name: 'Send invite' }).click();

    await expect(page).toHaveURL(at(`${project}/players`));
    await expect(page.locator('.flash-success')).toBeVisible();
    // An invite is not a player row until accepted. The invite state is the email in the test mail server.
    await expect
      .poll(async () => (await (await request.get(`http://mailpit:8025/api/v1/search?query=to:${encodeURIComponent(email)}`)).json()).messages_count, { timeout: 5000 })
      .toBe(1);
  });

  test('should search players by email @smoke', async ({ page }) => {
    const project = await firstProject(page);
    await page.goto(`${project}/players`);
    const first = page.locator('main tbody tr', { hasText: '@' }).first();
    const email = (await first.locator('td').first().innerText()).trim();

    await page.locator('input[name=q]').fill(email);
    await page.getByRole('button', { name: 'Search' }).click();

    await expect(page.locator('main tbody tr')).toHaveCount(1);
    await expect(page.locator('main tbody tr')).toContainText(email);
    await page.locator('input[name=q]').fill('no-such-player-zzz');
    await page.getByRole('button', { name: 'Search' }).click();
    await expect(page.locator('main tbody tr')).toHaveCount(0);
    await expect(page.locator('main')).toContainText('No players match “no-such-player-zzz”.');
  });

  test('should save a setting and stay on its tab @smoke', async ({ page }) => {
    const project = await firstProject(page);
    await page.goto(`${project}/settings`);
    await page.locator('.tabs').getByRole('link', { name: 'Browser origins' }).click();
    await page.locator('textarea[name=origins]').fill('https://smoke.example.test');

    await page.getByRole('button', { name: 'Save origins' }).click();

    await expect(page).toHaveURL(at(`${project}/settings/browser-origins`));
    await expect(page.locator('.flash-success')).toBeVisible();
    await expect(page.locator('textarea[name=origins]')).toHaveValue('https://smoke.example.test');
  });

  test('should keep the typed label when Quick fill changes the access @smoke', async ({ page }) => {
    const project = await firstProject(page);
    await page.goto(`${project}/management-tokens`);
    await page.locator('input[name=label]').fill('typed label');
    await page.locator('input[name=risky]:enabled').first().check();

    await page.getByRole('button', { name: 'Read and write' }).click();

    await expect(page.locator('input[name=label]')).toHaveValue('typed label');
    await expect(page.locator('input[name^=access_][value=write]:checked').first()).toBeVisible();
    // Quick fill never leaves risky access on.
    await expect(page.locator('input[name=risky]:checked')).toHaveCount(0);
  });

  test('should create a leaderboard and list it @smoke', async ({ page }, info) => {
    const project = await firstProject(page);
    const name = unique(info, 'smoke-board');
    await page.goto(`${project}/leaderboards/new`);
    await page.locator('input[name=name]').fill(name);

    await page.getByRole('button', { name: 'Create leaderboard' }).click();

    await expect(page).toHaveURL(at(`${project}/leaderboards`));
    await expect(page.locator('main').getByText(name)).toBeVisible();
  });

  test('should load a dialog with htmx and close it with Escape @smoke', async ({ page }) => {
    const project = await firstProject(page);
    await page.goto(`${project}/players`);

    await page.locator('button[hx-target="#modal-root"]').first().click();
    await expect(page.locator('#modal-root dialog[open]')).toBeVisible();
    await page.keyboard.press('Escape');

    await expect(page.locator('#modal-root dialog[open]')).toHaveCount(0);
  });

  test('should follow a link in the nav, in the Menu drawer on phone @smoke', async ({ page }, info) => {
    await page.goto(`${tenant}/projects`);

    await (await nav(page, info)).getByRole('link', { name: 'API keys' }).click();

    await expect(page).toHaveURL(at(`${tenant}/api-keys`));
    await expect(page.getByRole('heading', { name: 'API keys', level: 1 })).toBeVisible();
  });
});

test.describe('owner of tenant 1', () => {
  test.use({ storageState: '.auth/owner.json' });

  test('should go to the next page of players and back @smoke', async ({ page }) => {
    await page.goto(`${cp}/tenants/1/projects/1/players`);
    const first = await page.locator('main tbody tr').first().innerText();

    await page.getByRole('button', { name: 'Next' }).click();
    await expect(page.locator('.table-count')).toContainText('Showing 26 to');
    await page.getByRole('button', { name: 'Previous' }).click();

    await expect(page.locator('.table-count')).toContainText('Showing 1 to 25');
    expect(await page.locator('main tbody tr').first().innerText()).toBe(first);
  });

  test('should open Help from the nav @smoke', async ({ page }, info) => {
    await page.goto(`${cp}/tenants/1/projects`);

    await (await nav(page, info)).getByRole('link', { name: 'Help' }).click();

    await expect(page.getByRole('heading', { name: 'Concepts & quick start' })).toBeVisible();
  });
});

test.describe('admin', () => {
  test.use({ storageState: '.auth/admin.json' });

  test('should show a form error from htmx without reloading the page @smoke', async ({ page }) => {
    await page.goto(`${cp}/tenants/new`);
    await page.evaluate(() => ((window as any).smokeMarker = 'same page'));
    await page.locator('input[name=tenant_name]').fill(' ');
    await page.locator('input[name=project_name]').fill(' ');

    await page.locator('form[hx-post] button[type=submit]').click();

    await expect(page.locator('#signup-result [role="alert"]')).toBeVisible();
    expect(await page.evaluate(() => (window as any).smokeMarker)).toBe('same page');
  });

  test('should open Control panel users and Server settings from the nav @smoke', async ({ page }, info) => {
    await page.goto(cp);

    await (await nav(page, info)).getByRole('link', { name: 'Control panel users' }).click();
    await expect(page).toHaveURL(new RegExp(`${cp}/admin/users`));
    await expect(page.getByRole('heading', { level: 1 })).toBeVisible();
    await (await nav(page, info)).getByRole('link', { name: 'Server settings' }).click();

    await expect(page).toHaveURL(new RegExp(`${cp}/admin/settings`));
    await expect(page.getByRole('heading', { level: 1 })).toBeVisible();
  });
});

test.describe('player', () => {
  test('should sign in, open Friends and Security, and sign out @smoke', async ({ page }, info) => {
    test.skip(isPhone(info), 'sign-in limit: desktop only');
    await page.goto(`${pl}/login`);
    await page.locator('input[name=email]').fill('player@demo.ggscale');
    await page.locator('input[name=password]').fill('PlayerPass123!');
    await page.locator(`form[action="${pl}/login"] button[type=submit]`).click();
    await expect(page).toHaveURL(at(`${pl}`));

    await (await nav(page, info)).getByRole('link', { name: 'Friends' }).click();
    await expect(page.getByRole('heading', { name: 'Friends', level: 1 })).toBeVisible();
    await (await nav(page, info)).getByRole('link', { name: 'Security' }).click();
    await expect(page.getByRole('heading', { name: 'Two-factor authentication' })).toBeVisible();
    await (await nav(page, info)).getByRole('button', { name: 'Sign out' }).click();

    await expect(page).toHaveURL(new RegExp(`${pl}/login`));
    await expect(page.getByRole('heading', { name: 'Sign in to GG Scale' })).toBeVisible();
  });

  test.describe('player 2', () => {
    test.use({ storageState: '.auth/player2.json' });

    test('should add and remove a connection address @smoke', async ({ page }, info) => {
      // An account has one address per type, so only one project runs this.
      test.skip(isPhone(info), 'one address slot per type: desktop only');
      const host = `smoke-${Date.now()}.example.test:7777`;
      await page.goto(`${pl}/remote-addrs/new`);
      await page.locator('select[name=addr_type]').selectOption('dns');
      await page.locator('input[name=addr_value]').fill(host);

      await page.getByRole('button', { name: 'Save address' }).click();

      await expect(page).toHaveURL(at(`${pl}/remote-addrs`));
      const row = page.locator('main tbody tr', { hasText: host });
      await expect(row).toBeVisible();

      await row.getByRole('button', { name: 'Remove' }).click();
      await page.getByRole('button', { name: 'Remove address' }).click();

      await expect(page).toHaveURL(at(`${pl}/remote-addrs`));
      await expect(page.locator('main').getByText(host)).toHaveCount(0);
    });
  });
});
