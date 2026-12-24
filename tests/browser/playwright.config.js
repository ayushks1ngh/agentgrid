// Browser tests (ADR-082): every page at phone and desktop width, in light and dark, against a
// real pspd running in memory (no switch, no database). `make browser-test` runs them.
const { defineConfig } = require("@playwright/test");

const PORT = 19600;

module.exports = defineConfig({
  testDir: ".",
  timeout: 30_000,
  workers: 4,
  reporter: process.env.CI ? [["list"], ["github"]] : "list",
  use: { baseURL: `http://localhost:${PORT}`, trace: "retain-on-failure" },
  globalSetup: require.resolve("./setup.js"),
  webServer: {
    // Built first so the test timeout is not spent compiling.
    command: "cd ../../psp && go build -o ../tests/browser/.pspd ./cmd/pspd && cd ../tests/browser && ./.pspd",
    url: `http://127.0.0.1:${PORT}/api/config`,
    timeout: 180_000,
    reuseExistingServer: false,
    env: {
      PSP_ADDR: `127.0.0.1:${PORT}`,
      SWITCH_URL: "http://127.0.0.1:9", // nothing listens: pages must cope without the network
      PSP_USERS: "alice@alpha=Alice,bob@beta=Bob",
      MERCHANTS_FILE: "../../platform/config/merchants.dev.json",
      GATEWAY_PUBLIC_URL: `http://localhost:${PORT}`,
      GATEWAY_NOTIFIER: "log",
    },
  },
  projects: [
    { name: "phone-light", use: { viewport: { width: 360, height: 740 }, colorScheme: "light", isMobile: true, hasTouch: true } },
    { name: "phone-dark", use: { viewport: { width: 360, height: 740 }, colorScheme: "dark", isMobile: true, hasTouch: true } },
    { name: "desktop-light", use: { viewport: { width: 1280, height: 800 }, colorScheme: "light" } },
    { name: "desktop-dark", use: { viewport: { width: 1280, height: 800 }, colorScheme: "dark" } },
  ],
});
