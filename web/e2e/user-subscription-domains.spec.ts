import { test, expect, type Page } from "@playwright/test";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { QRCodeSVG } from "qrcode.react";
import {
  expectOnlyAccountUrl, expectSelectedDomain, fixtureSubscriptionPath, mockSession, mockSubscription, publicDomains,
} from "./subscription-domain-fixtures";
import en from "../src/i18n/locales/en.json" with { type: "json" };
import ko from "../src/i18n/locales/ko.json" with { type: "json" };
import zh from "../src/i18n/locales/zh.json" with { type: "json" };

function addressOptions(page: Page, messages = en) {
  return page.getByRole("radiogroup", { name: messages.user.connect.addressGroup, exact: true }).getByRole("radio");
}

async function expectAccountQr(page: Page, url: string) {
  const dialog = page.getByRole("dialog");
  const qr = dialog.getByRole("img", { name: en.user.devices.qrTitle, exact: true });
  await expect(qr).toBeVisible();
  const expectedSvg = renderToStaticMarkup(createElement(QRCodeSVG, { value: url, size: 220 }));
  const expectedPaths = [...expectedSvg.matchAll(/<path\b[^>]*\bd="([^"]+)"/g)].map((match) => match[1]);
  expect(expectedPaths.length).toBeGreaterThan(0);
  expect(await qr.locator("path").evaluateAll((paths) => paths.map((path) => path.getAttribute("d")))).toEqual(expectedPaths);
  await expect(dialog.getByRole("tab")).toHaveCount(0);
}

test.describe("PHS-027 user subscription domains", () => {
  test.beforeEach(async ({ page }) => {
    await mockSession(page, "user");
    await mockSubscription(page);
    await page.route("**/api/v1/user/connection-options", (route) => route.fulfill({ json: { wireguard: [], hysteria2: false } }));
    // Vite serves application modules under /src/api/, not the backend /api/.
    await page.route("**/src/api/**", (route) => route.continue());
  });

  test("baseline: default wins over order and manual choice keeps the account path", async ({ page }) => {
    // Given an intentionally unsorted public pool.
    await page.goto("/portal/devices");
    await expectSelectedDomain(page, "blocked.example.test");
    await expect(addressOptions(page)).toHaveText(["Address 1", "Address 2", "Address 3"]);
    await addressOptions(page).nth(1).click();
    await expectSelectedDomain(page, "timeout.example.test");
    // When the user manually chooses a different host.
    await addressOptions(page).nth(2).click();
    // Then only the host changes; the encoded account path survives.
    await expectSelectedDomain(page, "working.example.test");
  });

  test("public domains use https and drop any panel port", async ({ page }) => {
    await page.goto("/portal/devices");
    await expectOnlyAccountUrl(page, `https://blocked.example.test${fixtureSubscriptionPath}`);
  });

  test("the account token is percent-encoded exactly once and carries no format query", async ({ page }) => {
    await mockSubscription(page, "a b/ü?#");
    await page.goto("/portal/devices");
    await expectOnlyAccountUrl(page, "https://blocked.example.test/sub/a%20b%2F%C3%BC%3F%23");
    await expect(page.getByText("format=")).toHaveCount(0);
    await expect(page.locator("[href*='format=']")).toHaveCount(0);
  });

  test("an account without a plan shows the no-plan state and no subscription URL", async ({ page }) => {
    await page.route("**/api/v1/user/profile", (route) => route.fulfill({
      json: { name: "Browser fixture", email: "fixture@example.test", sub_token: "fixture/token+value" },
    }));
    await page.goto("/portal/devices");
    await expect(page.getByText(en.user.devices.noPlanTitle, { exact: true })).toBeVisible();
    await expect(page.getByText(en.user.devices.noPlanHint, { exact: true })).toBeVisible();
    await expect(page.locator("code")).toHaveCount(0);
    await expect(page.locator("input[readonly]")).toHaveCount(0);
    await expect(addressOptions(page)).toHaveCount(0);
    await expect(page.getByRole("tab")).toHaveCount(0);
  });

  for (const scenario of ["empty", "error", "malformed"] as const) {
    test(`${scenario} public pool falls back to the account URL on the panel origin`, async ({ page }) => {
      await page.route("**/api/v1/user/subscription-domains", (route) => route.fulfill({
        status: scenario === "error" ? 503 : 200,
        json: scenario === "empty" ? [] : { error: "fixture" },
      }));
      await page.goto("/portal/devices");
      await expectOnlyAccountUrl(page, new URL(fixtureSubscriptionPath, page.url()).toString());
      await expect(addressOptions(page)).toHaveCount(0);
      await expect(page.getByRole("button", { name: en.user.connect.testAddresses, exact: true })).toHaveCount(0);
    });
  }

  const malformedRows = [
    ...["user@valid.example.test", "valid.example.test/path", "valid.example.test?q=1", "valid.example.test#fragment",
      "*.example.test", "bad..example.test", "-bad.example.test", "bad_label.example.test", "999.1"].map((domain) => ({
      name: `invalid authority ${domain}`, row: { id: domain, domain, display_order: 0, is_default: true },
    })),
    { name: "legacy IPv4", row: { id: "ipv4", domain: "192.0.2.1", display_order: 0, is_default: true } },
    { name: "short IPv4", row: { id: "short-ipv4", domain: "192.1", display_order: 0, is_default: true } },
    { name: "hex IPv4", row: { id: "hex-ipv4", domain: "0xc0000201", display_order: 0, is_default: true } },
    { name: "IPv6", row: { id: "ipv6", domain: "2001:db8::1", display_order: 0, is_default: true } },
    { name: "bracketed IPv6", row: { id: "bracket-ipv6", domain: "[2001:db8::1]", display_order: 0, is_default: true } },
    { name: "hostname with port", row: { id: "port", domain: "valid.example.test:9443", display_order: 0, is_default: true } },
    { name: "missing domain", row: { id: "missing", display_order: 0, is_default: true } },
    { name: "empty domain", row: { id: "empty", domain: "", display_order: 0, is_default: true } },
    { name: "whitespace domain", row: { id: "space", domain: " \t ", display_order: 0, is_default: true } },
    { name: "numeric domain", row: { id: "number", domain: 42, display_order: 0, is_default: true } },
    { name: "URL instead of hostname", row: { id: "url", domain: "https://invalid.example.test/path", display_order: 0, is_default: true } },
    { name: "null row", row: null },
    { name: "primitive row", row: "invalid.example.test" },
    { name: "invalid ordering metadata", row: { id: "order", domain: "invalid.example.test", display_order: "zero", is_default: true } },
  ];

  test("verifier: canParse absent keeps ordinary numeric-label and punycode hosts while filtering invalid rows", async ({ page }) => {
    // Given a Safari/iOS 16-era URL API before any application code loads.
    await page.addInitScript(() => Object.defineProperty(URL, "canParse", { value: undefined, configurable: true }));
    const hosts = ["normal.example.test", "123.example.test", "xn--bcher-kva.example.test"];
    let rows: unknown[] = [...malformedRows.map(({ row }) => row), ...hosts.map((domain, display_order) => ({
      id: domain, domain, display_order, is_default: false,
    }))];
    await page.route("**/api/v1/user/subscription-domains", (route) => route.fulfill({ json: rows }));
    // When the mixed response loads, then only valid DNS hosts remain selectable.
    await page.goto("/portal/devices");
    expect(await page.evaluate(() => typeof URL.canParse)).toBe("undefined");
    await expect(addressOptions(page)).toHaveText(["Address 1", "Address 2", "Address 3"]);
    for (const [index, host] of hosts.entries()) {
      await addressOptions(page).nth(index).click();
      await expectSelectedDomain(page, host);
    }
    rows = malformedRows.map(({ row }) => row);
    await page.reload();
    await expectOnlyAccountUrl(page, new URL(fixtureSubscriptionPath, page.url()).toString());
    await expect(addressOptions(page)).toHaveCount(0);
    await expect(page.getByRole("button", { name: en.user.connect.testAddresses, exact: true })).toHaveCount(0);
  });

  test("QR dialog shows one account URL without format tabs and follows the selected domain", async ({ page }) => {
    await page.goto("/portal/devices");
    await page.getByRole("button", { name: en.user.connect.qr, exact: true }).click();
    await expectAccountQr(page, `https://blocked.example.test${fixtureSubscriptionPath}`);
    await page.keyboard.press("Escape");
    await expect(page.getByRole("dialog")).toHaveCount(0);
    await addressOptions(page).nth(2).click();
    await page.getByRole("button", { name: en.user.connect.qr, exact: true }).click();
    await expectAccountQr(page, `https://working.example.test${fixtureSubscriptionPath}`);
  });

  test("portal shows the account URL before an app is selected", async ({ page }) => {
    await page.goto("/portal/devices");
    await expectOnlyAccountUrl(page, `https://blocked.example.test${fixtureSubscriptionPath}`);
    await expect(page.getByRole("button", { name: en.user.devices.overrideTitle })).toHaveCount(0);
    await expect(page.locator("a[href*='/sub/']")).toHaveCount(0);
    await expect(page.locator("[href*='format=']")).toHaveCount(0);
    await expect(page.getByText("format=")).toHaveCount(0);
    await addressOptions(page).nth(2).click();
    await expectOnlyAccountUrl(page, `https://working.example.test${fixtureSubscriptionPath}`);
    await expect(page.getByRole("button", { name: en.user.connect.qr, exact: true })).toBeVisible();
  });

  test("Hysteria2 uses the selected subscription domain and the dedicated sing-box profile", async ({ page }) => {
    await page.route("**/api/v1/user/connection-options", (route) => route.fulfill({ json: { wireguard: [], hysteria2: true } }));
    await page.goto("/portal/devices");
    await page.getByRole("button", { name: /VPN app Choose your VPN app/ }).click();
    await page.getByRole("option", { name: "sing-box (Hysteria2)" }).click();
    const url = page.getByRole("textbox", { name: en.user.protocolConnect.singBoxUrl });
    await expect(url).toHaveValue(`https://blocked.example.test${fixtureSubscriptionPath}/sing-box?protocol=hysteria2`);
    await addressOptions(page).nth(2).click();
    await expect(url).toHaveValue(`https://working.example.test${fixtureSubscriptionPath}/sing-box?protocol=hysteria2`);
    await expect(page.getByRole("textbox", { name: en.user.connect.currentLink })).toHaveValue(`https://working.example.test${fixtureSubscriptionPath}`);
  });

  test("WireGuard creates a separate profile and downloads that server's configuration", async ({ page }) => {
    const device = { id: "new-wireguard-device", name: "Laptop", wireguard_only: true };
    await page.route("**/api/v1/user/connection-options", (route) => route.fulfill({
      json: { wireguard: [{ id: "seoul", name: "Seoul" }], hysteria2: false },
    }));
    await page.route("**/api/v1/user/devices", (route) => {
      if (route.request().method() === "POST") {
        expect(route.request().postDataJSON()).toEqual({ name: "Laptop", wireguard_only: true });
        return route.fulfill({ status: 201, json: device });
      }
      return route.fulfill({ json: [{ id: "legacy-account", name: "Account" }] });
    });
    await page.route("**/api/v1/user/devices/new-wireguard-device/wireguard?route_id=seoul", (route) => route.fulfill({
      contentType: "text/plain", body: "[Interface]\nPrivateKey = fixture\n[Peer]\nEndpoint = wg.example.test:51820\n",
    }));
    await page.goto("/portal/devices");
    await page.getByRole("button", { name: /VPN app Choose your VPN app/ }).click();
    await page.getByRole("option", { name: "WireGuard", exact: true }).click();
    await page.getByRole("textbox", { name: "Device name" }).fill("Laptop");
    await page.getByRole("button", { name: "Create profile", exact: true }).click();
    const [download] = await Promise.all([
      page.waitForEvent("download"),
      page.getByRole("button", { name: "Download .conf", exact: true }).click(),
    ]);
    expect(download.suggestedFilename()).toBe("Proxima.conf");
  });

  for (const { name, row } of malformedRows) {
    test(`verifier: ${name} leaves no unusable tab and preserves fallback`, async ({ page }) => {
      await page.route("**/api/v1/user/subscription-domains", (route) => route.fulfill({ json: [row] }));
      await page.goto("/portal/devices");
      await expectOnlyAccountUrl(page, new URL(fixtureSubscriptionPath, page.url()).toString());
      await expect(addressOptions(page)).toHaveCount(0);
      await expect(page.getByRole("button", { name: en.user.connect.testAddresses, exact: true })).toHaveCount(0);
    });
  }

  test("verifier: mixed malformed rows preserve valid domains and reload discards stale selection", async ({ page }) => {
    let rows: unknown[] = [...malformedRows.map(({ row }) => row), ...publicDomains];
    await page.route("**/api/v1/user/subscription-domains", (route) => route.fulfill({ json: rows }));
    await page.goto("/portal/devices");
    await expect(addressOptions(page)).toHaveText(["Address 1", "Address 2", "Address 3"]);
    await expectSelectedDomain(page, "blocked.example.test");
    await addressOptions(page).nth(1).click();
    await expectSelectedDomain(page, "timeout.example.test");
    await addressOptions(page).nth(2).click();
    await expectSelectedDomain(page, "working.example.test");
    rows = malformedRows.map(({ row }) => row);
    await page.reload();
    await expect(addressOptions(page)).toHaveCount(0);
    await expectOnlyAccountUrl(page, new URL(fixtureSubscriptionPath, page.url()).toString());
  });

  test("browser race selects working address, bounds timeout, retries and allows manual fallback", async ({ page }) => {
    await page.clock.install();
    const requests: string[] = [];
    let retry = false;
    await page.route("https://*.example.test/**", async (route) => {
      const request = route.request();
      requests.push(request.url());
      expect(request.method()).toBe("HEAD");
      expect(request.headers()["authorization"]).toBeUndefined();
      if (retry || request.url().includes("working.example.test")) {
        await route.fulfill({ status: 200, body: "" });
      } else if (request.url().includes("blocked.example.test")) {
        await route.abort("connectionrefused");
      }
    });
    await page.goto("/portal/devices");
    await page.getByRole("button", { name: en.user.connect.testAddresses, exact: true }).click();
    await expect.poll(() => requests.length).toBe(3);
    await expect(page.getByText(en.user.connect.testing, { exact: true })).toBeVisible();
    await page.clock.fastForward(8001);
    await expect(addressOptions(page)).toHaveText([
      "Address 1 ✕", "Address 2 ✕", "Address 3 ✓",
    ], { timeout: 3000 });
    await expectSelectedDomain(page, "working.example.test");
    // Probes hit the account URL itself, with the token still encoded.
    expect(requests.sort()).toEqual([
      `https://blocked.example.test${fixtureSubscriptionPath}`,
      `https://timeout.example.test${fixtureSubscriptionPath}`,
      `https://working.example.test${fixtureSubscriptionPath}`,
    ]);
    await addressOptions(page).nth(1).click();
    await expectSelectedDomain(page, "timeout.example.test");
    await expect(addressOptions(page).nth(1).getByLabel(en.user.connect.unreachable, { exact: true })).toBeVisible();
    retry = true;
    await page.getByRole("button", { name: en.user.connect.testAddresses, exact: true }).click();
    await expect(addressOptions(page)).toHaveText([
      "Address 1 ✓", "Address 2 ✓", "Address 3 ✓",
    ]);
    await expectSelectedDomain(page, "blocked.example.test");
    await expect.poll(() => requests.length).toBe(6);
  });

  test("all failed domains stay selectable and reload clears stale reachability", async ({ page }) => {
    await page.route("https://*.example.test/**", (route) => route.abort("connectionrefused"));
    await page.goto("/portal/devices");
    await page.getByRole("button", { name: en.user.connect.testAddresses, exact: true }).click();
    await expect(addressOptions(page)).toHaveText([
      "Address 1 ✕", "Address 2 ✕", "Address 3 ✕",
    ]);
    await addressOptions(page).nth(2).click();
    await expectSelectedDomain(page, "working.example.test");
    await page.reload();
    await expect(addressOptions(page)).toHaveText(["Address 1", "Address 2", "Address 3"]);
    await expectSelectedDomain(page, "blocked.example.test");
  });

  test("interrupted probes do not carry results into a remounted subscription page", async ({ page }) => {
    await page.route("https://*.example.test/**", () => {});
    for (let attempt = 0; attempt < 3; attempt++) {
      await page.goto("/portal/devices");
      await page.getByRole("button", { name: en.user.connect.testAddresses, exact: true }).click();
      await page.goto("/portal/account");
    }
    await page.goto("/portal/devices");
    await expect(addressOptions(page)).toHaveText(["Address 1", "Address 2", "Address 3"]);
    await expectSelectedDomain(page, "blocked.example.test");
  });

  for (const [language, messages] of Object.entries({ en, ko, zh })) {
    for (const width of [375, 1280]) {
      test(`${language} guidance and selection at ${width}px`, async ({ page }) => {
        await mockSession(page, "user", language);
        await mockSubscription(page);
        await page.route("**/src/api/**", (route) => route.continue());
        await page.setViewportSize({ width, height: 900 });
        const adminRequests: string[] = [];
        page.on("request", (request) => {
          if (request.url().includes("/api/v1/admin/")) adminRequests.push(request.url());
        });
        await page.goto("/portal/devices");
        await expect(page.getByText(messages.user.connect.step1Body, { exact: true })).toBeVisible();
        await expect(page.getByText(messages.user.connect.addressHintFull, { exact: true })).toBeVisible();
        await expect(page.getByText(messages.user.connect.whatBody, { exact: true })).toBeVisible();
        await addressOptions(page, messages).nth(2).click();
        await expectSelectedDomain(page, "working.example.test");
        await expect(page.getByRole("button", { name: messages.user.connect.testAddresses, exact: true })).toBeVisible();
        await expect(page.getByText(messages.admin.subscriptionDomains.healthTitle, { exact: true })).toHaveCount(0);
        expect(adminRequests).toEqual([]);
        expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
      });
    }
  }
});
