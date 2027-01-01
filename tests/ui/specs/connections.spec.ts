import { test, expect } from '../lib/guard';
import { openPage, scanPage } from '../lib/design';

// The connection pages need FLEET_PROJECT_PLUGINS (for example "agones") and
// SERVER_ENC_KEY in the UI stack. Without them the server answers 404 and
// these tests skip.
const connections = '/v1/control-panel/tenants/1/projects/1/fleets/connections';
const isPhone = (info: { project: { name: string } }) => info.project.name.endsWith('phone');

test.describe('fleet backend connections', () => {
  test.use({ storageState: '.auth/admin.json' });

  test.beforeEach(async ({ page }) => {
    const response = await page.request.get(connections);
    test.skip(response.status() === 404, 'fleet connections are off in this stack');
  });

  test('should show the list or the locked section with the design rules', async ({ page }, info) => {
    await openPage(page, connections);

    await expect(page.getByRole('heading', { level: 1 })).toHaveText(/Backend connections/);
    expect(await scanPage(page, { phone: isPhone(info) })).toEqual([]);
  });

  test('should offer a change request when the grant is missing', async ({ page }) => {
    await openPage(page, connections);
    const locked = page.getByText('Backend connections are locked');
    test.skip((await locked.count()) === 0, 'the tenant has the grant');

    await expect(page.locator('form[action$="/settings/change-requests"] input[name=feature][value=fleet_connections]')).toHaveCount(1);
  });

  test('should render each secret input empty on the new form', async ({ page }, info) => {
    await openPage(page, connections + '/new');
    const plugin = page.locator('select[name=plugin]');
    test.skip((await plugin.count()) === 0, 'the tenant has no grant, so the form is locked');

    // The page renders the fields of the first plugin; a change loads them again.
    const loaded = page.waitForResponse((r) => r.url().includes('/connections/new/form'));
    await plugin.dispatchEvent('change');
    await loaded;

    const secrets = page.locator('#connection-fields input[type=password]');
    for (const input of await secrets.all()) {
      await expect(input).toHaveValue('');
      await expect(input).toHaveAttribute('autocomplete', 'new-password');
    }
    expect(await scanPage(page, { phone: isPhone(info) })).toEqual([]);
  });

  test('should link the connections from the fleets page', async ({ page }) => {
    await openPage(page, '/v1/control-panel/tenants/1/projects/1/fleets');

    await expect(page.getByRole('button', { name: 'Backend connections' })).toHaveAttribute('href', connections);
  });
});
