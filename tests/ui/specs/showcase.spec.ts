import type { Browser, Page, TestInfo } from '@playwright/test';
import { test, expect } from '../lib/guard';
import { openPage } from '../lib/design';

// Pictures for the docs and the website. Nothing is compared and nothing fails on a pixel change.
// Run with `make ui-showcase`. The PNG files go to tests/ui/showcase (not tracked).
test.skip(!process.env.SHOWCASE, 'set SHOWCASE=1 (make ui-showcase)');

const cp = '/v1/control-panel';
const tenant = `${cp}/tenants/1`;
const project = `${tenant}/projects/1`;
const pl = '/v1/players/account';

type Role = 'admin' | 'owner' | 'owner2' | 'player' | 'anon';

// One browser context per shot: desktop 1440x900 at 2x, phone 390x844 at 3x.
async function shoot(
  browser: Browser,
  info: TestInfo,
  role: Role,
  name: string,
  run: (page: Page, phone: boolean) => Promise<void>,
  fullPage = true,
  phoneHeight = 844,
) {
  const phone = info.project.name.endsWith('phone');
  const device = phone ? 'phone' : 'desktop';
  const context = await browser.newContext({
    baseURL: info.project.use.baseURL,
    storageState: role === 'anon' ? undefined : `.auth/${role}.json`,
    colorScheme: 'dark',
    viewport: phone ? { width: 390, height: phoneHeight } : { width: 1440, height: 900 },
    deviceScaleFactor: phone ? 3 : 2,
    isMobile: phone,
    hasTouch: phone,
  });
  const page = await context.newPage();
  await run(page, phone);
  await page.screenshot({ path: `showcase/${name}-${device}.png`, fullPage, animations: 'disabled' });
  await context.close();
}

const open = (path: string) => (page: Page) => openPage(page, path);

// fullPage is off for the very long lists: the shot shows the first screen.
type Shot = { name: string; role: Role; path: string; fullPage?: boolean };

const shots: Shot[] = [
  { name: 'control-panel-sign-in', role: 'anon', path: `${cp}/login` },
  { name: 'control-panel-account-tenants', role: 'owner', path: cp },
  { name: 'control-panel-game-projects', role: 'owner', path: `${tenant}/projects` },
  { name: 'control-panel-players', role: 'owner', path: `${project}/players`, fullPage: false },
  { name: 'control-panel-player-detail', role: 'owner', path: `${project}/players/1` },
  { name: 'control-panel-leaderboards', role: 'owner', path: `${project}/leaderboards` },
  { name: 'control-panel-leaderboard-detail', role: 'owner', path: `${project}/leaderboards/1` },
  { name: 'control-panel-fleets', role: 'owner', path: `${project}/fleets` },
  { name: 'control-panel-allocations', role: 'owner', path: `${project}/allocations` },
  { name: 'control-panel-matchmaker', role: 'owner', path: `${project}/matchmaker` },
  { name: 'control-panel-api-keys', role: 'owner', path: `${tenant}/api-keys` },
  { name: 'control-panel-team', role: 'owner', path: `${tenant}/team` },
  { name: 'control-panel-limits', role: 'owner', path: `${tenant}/rate-limits`, fullPage: false },
  { name: 'control-panel-server-settings', role: 'admin', path: `${cp}/admin/settings` },
  { name: 'player-sign-in', role: 'anon', path: `${pl}/login` },
  { name: 'player-account', role: 'player', path: `${pl}/` },
  { name: 'player-friends', role: 'player', path: `${pl}/friends` },
  { name: 'player-security', role: 'player', path: `${pl}/2fa` },
];

for (const s of shots) {
  test(`should capture ${s.name} @showcase`, async ({ browser }, info) => {
    await shoot(browser, info, s.role, s.name, open(s.path), s.fullPage);
  });
}

test('should capture control panel navigation @showcase', async ({ browser }, info) => {
  await shoot(
    browser,
    info,
    'owner',
    'control-panel-navigation',
    async (page, phone) => {
      await openPage(page, `${project}/players`);
      if (!phone) return;
      await page.locator('.nav-drawer > summary').click();
      await page.locator('.nav-drawer[open]').waitFor();
    },
    false,
    // The open menu panel scrolls when it is taller than the screen; this height shows every link.
    1100,
  );
});

// A new key on tenant 2, so the key lists of tenant 1 stay the same. The key is only valid in the throwaway test stack.
test('should capture the one-time API key @showcase', async ({ browser }, info) => {
  await shoot(browser, info, 'owner2', 'control-panel-api-key-created', async (page) => {
    await openPage(page, `${cp}/tenants/2/api-keys/new`);
    await page.locator('input[name=label]').fill('Demo game client');
    await page.getByRole('button', { name: 'Create API key' }).click();
    await expect(page.getByText('Store this API key now')).toBeVisible();
  }, false);
});

test('should capture an inline form error @showcase', async ({ browser }, info) => {
  await shoot(browser, info, 'admin', 'control-panel-form-error', async (page) => {
    await openPage(page, `${cp}/tenants/new`);
    await page.locator('input[name=tenant_name]').fill(' ');
    await page.locator('input[name=project_name]').fill(' ');
    await page.locator('form[hx-post] button[type=submit]').click();
    await page.locator('#signup-result [role="alert"]').waitFor();
  }, false);
});
