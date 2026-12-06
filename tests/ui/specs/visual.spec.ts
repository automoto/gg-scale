import { test, expect } from '../lib/guard';
import { longNameProject, openPage, playerAccountDetail, playerGamePath, snap } from '../lib/design';

const cp = '/v1/control-panel';
const players = `${cp}/tenants/1/projects/1/players`;
const account = '/v1/players/account';

test.describe('anon', () => {
  test.use({ storageState: { cookies: [], origins: [] } });

  test('should match control panel login @visual', async ({ page }) => {
    await openPage(page, `${cp}/login`);
    await snap(page, 'control-panel-login');
  });

  test('should match control panel login with an error @visual', async ({ page }) => {
    await openPage(page, `${cp}/login`);
    await page.fill('#email', 'nobody@demo.ggscale');
    await page.fill('#password', 'WrongPass123!');
    await page.click('button[type=submit]');
    await expect(page.locator('[role=alert]')).toBeVisible();
    await snap(page, 'control-panel-login-error');
  });

  test('should match control panel request access @visual', async ({ page }) => {
    await openPage(page, `${cp}/request-access`);
    await snap(page, 'control-panel-request-access');
  });

  test('should match player signup @visual', async ({ page }) => {
    await openPage(page, `${account}/signup`);
    await snap(page, 'player-signup');
  });

  test('should match player login @visual', async ({ page }) => {
    await openPage(page, `${account}/login`);
    await snap(page, 'player-login');
  });
});

test.describe('admin', () => {
  test.use({ storageState: '.auth/admin.json' });

  test('should match tenant list @visual', async ({ page }) => {
    await openPage(page, cp);
    await snap(page, 'tenant-list');
  });

  test('should match platform users @visual', async ({ page }) => {
    await openPage(page, `${cp}/admin/users`);
    await snap(page, 'platform-users');
  });

  test('should match tenant sign-ups @visual', async ({ page }) => {
    await openPage(page, `${cp}/admin/tenant-signups`);
    await snap(page, 'tenant-signups');
  });

  test('should match change requests @visual', async ({ page }) => {
    await openPage(page, `${cp}/admin/change-requests`);
    await snap(page, 'change-requests');
  });

  test('should match player account detail @visual', async ({ page }) => {
    await openPage(page, await playerAccountDetail(page));
    await snap(page, 'player-account-detail');
  });

  test('should match invite platform admin with an error @visual', async ({ page }) => {
    // A blank email fails validation, so no invite is written.
    await openPage(page, `${cp}/admin/team/invite`);
    await page.locator('main form').evaluate((f) => ((f as HTMLFormElement).noValidate = true));
    await page.locator('input[name=email]').fill(' ');
    await page.locator('main form button[type=submit]').click();
    await expect(page.locator('.field-error')).toBeVisible();
    await snap(page, 'invite-platform-admin-error');
  });
});

test.describe('owner', () => {
  test.use({ storageState: '.auth/owner.json' });

  test('should match project players @visual', async ({ page }) => {
    await openPage(page, players);
    await snap(page, 'project-players');
  });

  test('should match project players with the drawer open @visual', async ({ page }, info) => {
    test.skip(!info.project.name.endsWith('phone'), 'phone only');
    await openPage(page, players);
    await page.locator('.nav-drawer > summary').click();
    await expect(page.locator('.nav-drawer')).toHaveAttribute('open', '');
    await snap(page, 'project-players-drawer', false);
  });
});

test.describe('owner tenant pages', () => {
  test.use({ storageState: '.auth/owner.json' });
  const tenant = `${cp}/tenants/1`;

  test('should match api keys @visual', async ({ page }) => {
    await openPage(page, `${tenant}/api-keys`);
    await snap(page, 'api-keys');
  });

  test('should match the api key features dialog @visual', async ({ page }) => {
    await openPage(page, `${tenant}/api-keys`);
    await page.getByRole('button', { name: 'Manage features' }).first().click();
    await page.locator('#modal-root dialog[open]').waitFor();
    await snap(page, 'api-key-features-dialog', false);
  });

  test('should match tenant settings @visual', async ({ page }) => {
    await openPage(page, `${tenant}/settings`);
    await snap(page, 'tenant-settings');
  });

  test('should match new project with an error @visual', async ({ page }) => {
    // A blank name fails validation, so nothing is written to tenant 1.
    await openPage(page, `${tenant}/projects/new`);
    await page.locator('form[action$="/projects"]').evaluate((f) => ((f as HTMLFormElement).noValidate = true));
    await page.locator('input[name=name]').fill(' ');
    await page.locator('form[action$="/projects"] button[type=submit]').click();
    await expect(page.locator('.field-error')).toBeVisible();
    await snap(page, 'new-project-error');
  });
});

test.describe('owner project pages', () => {
  test.use({ storageState: '.auth/owner.json' });
  const project = `${cp}/tenants/1/projects/1`;

  test('should match player detail @visual', async ({ page }) => {
    await openPage(page, `${project}/players/1`);
    await snap(page, 'player-detail');
  });

  test('should match the link player dialog @visual', async ({ page }) => {
    await openPage(page, players);
    await page.locator('button[hx-target="#modal-root"]').first().click();
    await page.locator('#modal-root dialog[open]').waitFor();
    await snap(page, 'link-player-dialog', false);
  });

  test('should match leaderboards @visual', async ({ page }) => {
    await openPage(page, `${project}/leaderboards`);
    await snap(page, 'leaderboards');
  });

  test('should match new leaderboard with an error @visual', async ({ page }) => {
    // A blank name fails validation, so nothing is written to tenant 1.
    await openPage(page, `${project}/leaderboards/new`);
    await page.locator('main form').evaluate((f) => ((f as HTMLFormElement).noValidate = true));
    await page.locator('input[name=name]').fill(' ');
    await page.locator('main form button[type=submit]').click();
    await expect(page.locator('.field-error')).toBeVisible();
    await snap(page, 'new-leaderboard-error');
  });

  // The long-name project has no players and no leaderboards.
  test('should match the long-name project players empty state @visual', async ({ page }) => {
    await openPage(page, `${await longNameProject(page)}/players`);
    await snap(page, 'long-name-players');
  });

  test('should match the long-name project leaderboards empty state @visual', async ({ page }) => {
    await openPage(page, `${await longNameProject(page)}/leaderboards`);
    await snap(page, 'long-name-leaderboards');
  });
});

test.describe('player', () => {
  test.use({ storageState: '.auth/player.json' });

  test('should match player account @visual', async ({ page }) => {
    await openPage(page, account);
    await snap(page, 'player-account');
  });

  test('should match player friends @visual', async ({ page }) => {
    await openPage(page, `${account}/friends`);
    await snap(page, 'player-friends');
  });

  test('should match player connection addresses @visual', async ({ page }) => {
    await openPage(page, `${account}/remote-addrs`);
    await snap(page, 'player-remote-addrs');
  });

  test('should match player new connection address with an error @visual', async ({ page }) => {
    await openPage(page, `${account}/remote-addrs/new`);
    await page.locator('main input[name=addr_value]').fill('not a valid address');
    await page.locator('main form button[type=submit]').click();
    await expect(page.locator('.field-error').first()).toBeVisible();
    await snap(page, 'player-remote-addr-error');
  });

  test('should match player two-factor @visual', async ({ page }) => {
    await openPage(page, `${account}/2fa`);
    await snap(page, 'player-two-factor');
  });

  test('should match player unlink game @visual', async ({ page }) => {
    await openPage(page, await playerGamePath(page, 'unlink'));
    await snap(page, 'player-unlink');
  });

  test('should match player delete game data @visual', async ({ page }) => {
    await openPage(page, await playerGamePath(page, 'delete'));
    await snap(page, 'player-delete-data');
  });

  test('should match player account with the drawer open @visual', async ({ page }, info) => {
    test.skip(!info.project.name.endsWith('phone'), 'phone only');
    await openPage(page, account);
    await page.locator('.nav-drawer > summary').click();
    await expect(page.locator('.nav-drawer')).toHaveAttribute('open', '');
    await snap(page, 'player-account-drawer', false);
  });
});
