import { test, expect } from '../lib/guard';

// The guard must fail a test that breaks the CSP. test.fail() makes this test
// pass only when the guard's own check fails, so a dead guard turns it red.
test('should fail the guard when a page breaks the CSP', async ({ page }) => {
  test.fail();
  await page.goto('/v1/control-panel/login');

  // Inline <style> is blocked by style-src 'self'.
  await page.evaluate(() => {
    const style = document.createElement('style');
    style.textContent = 'body { color: red }';
    document.head.appendChild(style);
  });

  // Make sure the browser raised the violation, so a quiet page is not a pass.
  await expect
    .poll(() => page.evaluate(() => getComputedStyle(document.body).color))
    .not.toBe('rgb(255, 0, 0)');
});
