import { test as setup, expect } from '@playwright/test';

const dashboardPassword = 'Password123!';
const playerPassword = 'PlayerPass123!';

// The server allows 10 sign-in posts per minute per IP, failed ones too. A full run posts up to 9: 5 here (admin,
// owner, owner 2, player, player 2), 2 desktop sign-in flows (flows.spec.ts) and 2 "login with an error" shots
// (visual.spec.ts). The CI smoke run posts 7. Check that count before you add a sign-in.
async function signIn(page, loginPath: string, email: string, password: string, file: string, loggedInPath: RegExp) {
  await page.goto(loginPath);
  await page.locator('input[name=email]').fill(email);
  await page.locator('input[name=password]').fill(password);
  await page.locator(`form[action="${loginPath}"] button[type=submit]`).click();
  await expect(page).toHaveURL(loggedInPath);
  await page.context().storageState({ path: file });
}

setup('should sign in admin', async ({ page }) => {
  await signIn(page, '/v1/control-panel/login', 'admin@demo.ggscale', dashboardPassword, '.auth/admin.json', /\/v1\/control-panel\/?$/);
  // The request access form is closed by default; the auth pages need it open.
  await page.goto('/v1/control-panel/admin/tenant-signups');
  const enable = page.getByRole('button', { name: 'Enable public sign-up' });
  if (await enable.count()) {
    await enable.click();
    await expect(page.locator('.flash-success')).toBeVisible();
  }
  await expect(page.locator('section.card', { hasText: 'Public sign-up' }).locator('.badge-active')).toHaveText('enabled');
});

setup('should sign in owner', async ({ page }) => {
  await signIn(page, '/v1/control-panel/login', 'owner-1@demo.ggscale', dashboardPassword, '.auth/owner.json', /\/v1\/control-panel\/?$/);
});

// Flows that create rows act as the owner of the second tenant, so the first tenant stays fixed for screenshots.
setup('should sign in owner of tenant 2', async ({ page }) => {
  await signIn(page, '/v1/control-panel/login', 'owner-2@demo.ggscale', dashboardPassword, '.auth/owner2.json', /\/v1\/control-panel\/?$/);
});

setup('should sign in player', async ({ page }) => {
  await signIn(page, '/v1/players/account/login', 'player@demo.ggscale', playerPassword, '.auth/player.json', /\/v1\/players\/account\/?$/);
});

// Flows that change player data act as a second player, so the demo player stays fixed for screenshots.
setup('should sign in player 2', async ({ page }) => {
  await signIn(page, '/v1/players/account/login', 'player2@demo.ggscale', playerPassword, '.auth/player2.json', /\/v1\/players\/account\/?$/);
});
