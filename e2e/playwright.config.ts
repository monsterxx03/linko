import { defineConfig } from '@playwright/test';
import fs from 'node:fs';

const macChromePath = '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome';
const executablePath =
  process.env.CHROMIUM_EXECUTABLE ||
  (fs.existsSync(macChromePath) ? macChromePath : undefined);

export default defineConfig({
  testDir: './tests',
  timeout: 30_000,
  expect: {
    timeout: 10_000,
  },
  fullyParallel: false,
  workers: 1,
  reporter: [['list']],
  use: {
    headless: true,
    launchOptions: executablePath ? { executablePath } : undefined,
    permissions: ['clipboard-read', 'clipboard-write'],
  },
});
