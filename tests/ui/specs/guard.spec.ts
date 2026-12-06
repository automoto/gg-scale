import { test } from '../lib/guard';

// The guard must fail a test that breaks the CSP. test.fail() makes this test
// pass only when the guard's own check fails, so a dead guard or a missing CSP
// turns it red. Nothing in the body may fail: test.fail() would count that as
// a pass.
test('should fail the guard when a page breaks the CSP', async ({ page }) => {
  test.fail();
  await page.goto('/v1/control-panel/login');
  // Give the violation report time to reach the guard. The wait cannot fail.
  const reported = page
    .waitForEvent('console', { predicate: (m) => /Content[ -]Security[ -]Policy/i.test(m.text()), timeout: 2000 })
    .catch(() => {});

  // Inline <style> is blocked by style-src 'self'.
  await page.evaluate(() => {
    const style = document.createElement('style');
    style.textContent = 'body { color: red }';
    document.head.appendChild(style);
  });

  await reported;
});
