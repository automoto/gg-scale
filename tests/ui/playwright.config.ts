import { defineConfig, devices } from '@playwright/test';

const baseURL = process.env.BASE_URL ?? 'http://localhost:18080';

// Pages are the same in all four projects; only the viewport and engine differ.
const browsers = [
  { name: 'chromium-desktop', use: { ...devices['Desktop Chrome'], viewport: { width: 1280, height: 800 } } },
  { name: 'firefox-desktop', use: { ...devices['Desktop Firefox'], viewport: { width: 1280, height: 800 } } },
  { name: 'chromium-phone', use: { ...devices['Pixel 7'] } },
  {
    name: 'firefox-phone',
    // Playwright Firefox does not support isMobile.
    use: { ...devices['Desktop Firefox'], viewport: { width: 390, height: 844 }, hasTouch: true },
  },
];

export default defineConfig({
  testDir: '.',
  outputDir: 'test-results',
  reporter: [['list'], ['html', { open: 'never' }]],
  fullyParallel: true,
  retries: 0,
  // Fail fast: a broken page should not wait out long timeouts.
  timeout: 15000,
  expect: { timeout: 2000 },
  use: { baseURL, colorScheme: 'dark' },
  projects: [
    { name: 'setup', testMatch: 'auth.setup.ts', use: { ...devices['Desktop Chrome'] } },
    // Runs against an empty database, before seeding.
    { name: 'fresh', testMatch: 'specs/fresh.spec.ts', use: { ...devices['Desktop Chrome'] } },
    ...browsers.map((b) => ({
      ...b,
      testMatch: 'specs/!(fresh).spec.ts',
      dependencies: ['setup'],
    })),
  ],
});
