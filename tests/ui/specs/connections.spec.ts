import { test, expect } from '../lib/guard';
import { openPage, scanPage } from '../lib/design';
import type { Page } from '@playwright/test';

// The UI stack sets FLEET_PROJECT_PLUGINS=agones and a test SERVER_ENC_KEY
// (tests/ui/compose.yml), so the connection pages are on: a 404 fails these
// tests. The seed gives "PixelForge Games" both grants and "Voidwalkers LLC"
// only dedicated_servers (scripts/ggscale-seed/main.go).
const granted = { tenant: 'PixelForge Games', project: 'Pixel Dungeons' };
const locked = { tenant: 'Voidwalkers LLC', project: 'Void Hunter' };
const isPhone = (info: { project: { name: string } }) => info.project.name.endsWith('phone');

// Returns the base path of a seeded project, found by the tenant name on the
// tenant list and the project name on the project list of that tenant.
async function projectPath(page: Page, names: { tenant: string; project: string }): Promise<string> {
  await openPage(page, '/v1/control-panel');
  const tenantHref = await page.locator('main a', { hasText: names.tenant }).first().getAttribute('href');
  const projects = tenantHref?.match(/^\/v1\/control-panel\/tenants\/\d+\/projects$/)?.[0];
  expect(projects, `link of ${names.tenant}`).toBeTruthy();
  await openPage(page, projects!);
  const href = await page.locator('main a', { hasText: names.project }).first().getAttribute('href');
  const base = href?.match(/^\/v1\/control-panel\/tenants\/\d+\/projects\/\d+/)?.[0];
  expect(base, `link of ${names.project}`).toBeTruthy();
  return base!;
}

test.describe('fleet backend connections', () => {
  test.use({ storageState: '.auth/admin.json' });

  test('should list the connections of a tenant with the grant', async ({ page }, info) => {
    const connections = (await projectPath(page, granted)) + '/fleets/connections';

    await openPage(page, connections);

    await expect(page.getByRole('heading', { level: 1 })).toHaveText('Backend connections');
    await expect(page.getByText('Backend connections are locked')).toHaveCount(0);
    expect(await scanPage(page, { phone: isPhone(info) })).toEqual([]);
  });

  test('should show the locked section with a change request to a tenant without the grant', async ({ page }, info) => {
    const connections = (await projectPath(page, locked)) + '/fleets/connections';

    await openPage(page, connections);

    await expect(page.getByText('Backend connections are locked')).toHaveCount(1);
    await expect(page.locator('form[action$="/settings/change-requests"] input[name=feature][value=fleet_connections]')).toHaveCount(1);
    expect(await scanPage(page, { phone: isPhone(info) })).toEqual([]);
  });

  test('should render each secret input empty on the new form', async ({ page }, info) => {
    const connections = (await projectPath(page, granted)) + '/fleets/connections';
    await openPage(page, connections + '/new');
    await expect(page.locator('select[name=plugin] option[value=agones]')).toHaveCount(1);

    // The page renders the fields of the first plugin; a change loads them again.
    const loaded = page.waitForResponse((r) => r.url().includes('/connections/new/form'));
    await page.locator('select[name=plugin]').selectOption('agones');
    expect((await loaded).status()).toBe(200);

    const secrets = page.locator('#connection-fields input[type=password]');
    await expect(secrets).not.toHaveCount(0);
    for (const input of await secrets.all()) {
      await expect(input).toHaveValue('');
      await expect(input).toHaveAttribute('autocomplete', 'new-password');
    }
    expect(await scanPage(page, { phone: isPhone(info) })).toEqual([]);
  });

  test('should link the connections from the fleets page', async ({ page }) => {
    const base = await projectPath(page, granted);

    await openPage(page, base + '/fleets');

    await expect(page.getByRole('button', { name: 'Backend connections' })).toHaveAttribute('href', base + '/fleets/connections');
  });
});
