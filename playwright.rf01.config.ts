import { defineConfig } from '@playwright/test';

export default defineConfig({
  testDir: 'tests/e2e/rf01',
  workers: 1,
  fullyParallel: false,
  timeout: 120000,
  expect: { timeout: 20000 },
  reporter: [
    ['list'],
    ['html', { open: 'never', outputFolder: 'playwright-report/rf01' }],
    ['json', { outputFile: 'playwright-report/rf01/results.json' }],
  ],
  use: {
    baseURL: process.env.RF01_WEB_ORIGIN,
    ignoreHTTPSErrors: true,
    channel: process.env.PLAYWRIGHT_CHANNEL || (process.env.CI ? undefined : 'chrome'),
    viewport: { width: 1440, height: 900 },
    trace: 'retain-on-failure',
    screenshot: 'only-on-failure',
    video: 'off',
    launchOptions: {
      args: ['--no-proxy-server', '--enable-unsafe-swiftshader'],
    },
  },
});
