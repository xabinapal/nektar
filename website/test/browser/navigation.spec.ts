import type { Page } from "@playwright/test";
import { base, expect, test } from "./site-fixture";

async function delayScripts(page: Page) {
  const scripts = Promise.withResolvers<void>();
  await page.route("**/*.js", async (route) => {
    await scripts.promise;
    await route.fallback();
  });
  return scripts.resolve;
}

test("search and packet controls keep their layout while scripts load", async ({
  page,
}) => {
  const resume = await delayScripts(page);
  await page.goto(`${base}/`, { waitUntil: "commit" });
  const search = page.getByRole("button", { name: "Search docs" });
  const inbound = page.getByRole("button", { name: "Inbound" });
  await expect(search).toBeVisible();
  await expect(search).toBeDisabled();
  await expect(inbound).toBeVisible();
  const positions = () =>
    Promise.all([search.boundingBox(), inbound.boundingBox()]);
  const before = await positions();
  resume();
  await page.waitForLoadState("load");
  await expect(search).toBeEnabled();
  expect(await positions()).toEqual(before);
});

test("late webfonts do not reflow the heading or navigation", async ({
  page,
}) => {
  await page.emulateMedia({ reducedMotion: "reduce" });
  await page.setViewportSize({ width: 390, height: 844 });
  const fonts = Promise.withResolvers<void>();
  const requested: string[] = [];
  await page.route("**/*.woff2", async (route) => {
    requested.push(route.request().url());
    await fonts.promise;
    await route.fallback();
  });
  const boxes = () =>
    page
      .locator("header, main h1, main, .snippet")
      .evaluateAll((nodes) =>
        nodes.map((node) => [node.clientWidth, node.clientHeight]),
      );
  try {
    await page.goto(`${base}/`, { waitUntil: "domcontentloaded" });
    const preloads = await page
      .locator('head link[as="font"]')
      .evaluateAll((links) =>
        links.map((node) => (node as HTMLLinkElement).href),
      );
    if (!preloads.length) {
      expect(requested).toEqual([]);
      return;
    }
    // Allow optional faces to reach their fallback before releasing the requests.
    await page.waitForTimeout(300);
    const before = await boxes();
    fonts.resolve();
    await page.evaluate(() => document.fonts.ready);
    await page.waitForLoadState("load");
    expect(await boxes()).toEqual(before);
    expect(requested).toEqual(expect.arrayContaining(preloads));
    expect(new Set(requested).size).toBe(requested.length);
  } finally {
    fonts.resolve();
  }
});

test("desktop navigation follows the project base and identifies the current section @subpath", async ({
  page,
}) => {
  await page.goto(`${base}/`);
  const nav = page.getByRole("navigation", { name: "Main navigation" });
  const destinations = ["Overview", "Why Nektar", "Documentation"];
  await expect(nav.getByRole("link")).toHaveText(destinations);
  const footer = page.getByRole("contentinfo");
  await expect(footer.locator("a:not(.brand)")).toHaveText([
    ...destinations,
    "GitHub",
    "Back to top",
  ]);
  for (const name of ["Nektar on GitHub", "View on GitHub", "GitHub"]) {
    await expect(page.getByRole("link", { name, exact: true })).toHaveAttribute(
      "href",
      "https://github.com/dvzrio/nektar",
    );
  }
  await expect(nav.getByText("Overview")).toHaveAttribute(
    "aria-current",
    "page",
  );
  await nav.getByText("Why Nektar").click();
  await expect(page).toHaveURL(`${base}/why/`);
  await expect(nav.getByText("Why Nektar")).toHaveAttribute(
    "aria-current",
    "page",
  );
  await nav.getByText("Documentation").click();
  await expect(page).toHaveURL(`${base}/docs/`);
  await expect(nav.getByText("Documentation")).toHaveAttribute(
    "aria-current",
    "page",
  );
  await page
    .getByRole("navigation", { name: "Documentation", exact: true })
    .getByText("Architecture")
    .click();
  await expect(nav.getByText("Documentation")).toHaveAttribute(
    "aria-current",
    "true",
  );
  await footer.getByRole("link", { name: "Back to top" }).click();
  await expect(page.locator("#top")).toBeInViewport();
});

test("mobile menu supports keyboard dismissal, outside clicks and resize", async ({
  page,
}) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto(`${base}/`);
  const nav = page.getByRole("navigation", { name: "Main navigation" });
  const menu = page.getByRole("button", { name: "Open menu" });
  await expect(nav).toBeHidden();
  await menu.press("Enter");
  await expect(nav.getByText("Overview")).toBeFocused();
  await page.keyboard.press("Escape");
  await expect(menu).toBeFocused();
  await expect(nav).toBeHidden();
  await menu.click();
  const tab = page.context().waitForEvent("page");
  await nav.locator("a").first().click({ button: "middle" });
  await (await tab).close();
  await expect(nav).toBeHidden();
  await menu.click();
  await page.locator("h1").click();
  await expect(nav).toBeHidden();
  await menu.click();
  await page.getByRole("button", { name: "Search docs" }).click();
  await expect(page.getByRole("dialog")).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(nav).toBeHidden();
  await menu.click();
  await page.setViewportSize({ width: 1200, height: 850 });
  await expect(nav).toBeVisible();
  await page.setViewportSize({ width: 390, height: 844 });
  await expect(menu).toHaveAttribute("aria-expanded", "false");
  await expect(nav).toBeHidden();
});

test("the mobile guide and main navigation work independently", async ({
  page,
}) => {
  await page.setViewportSize({ width: 375, height: 812 });
  const resume = await delayScripts(page);
  await page.goto(`${base}/docs/`, { waitUntil: "commit" });
  const guide = page.getByRole("navigation", {
    name: "Documentation",
    exact: true,
  });
  const browse = guide.getByRole("button", { name: "Browse documentation" });
  await expect(browse).toBeVisible();
  const before = await guide.boundingBox();
  resume();
  await expect(browse).toBeEnabled();
  expect(await guide.boundingBox()).toEqual(before);
  await browse.press("Enter");
  await guide.getByText("Guides", { exact: true }).press("Enter");
  await guide.getByRole("link", { name: "Configure a gateway" }).press("Enter");
  await expect(page).toHaveURL(`${base}/docs/gateway/`);
  await expect(browse).toHaveAttribute("aria-expanded", "false");
  await page.getByRole("button", { name: "Open menu" }).click();
  await page
    .getByRole("navigation", { name: "Main navigation" })
    .getByText("Overview")
    .click();
  await expect(page).toHaveURL(`${base}/`);
  await expect(page.getByRole("button", { name: "Open menu" })).toHaveAttribute(
    "aria-expanded",
    "false",
  );
});

for (const mode of ["disabled", "blocked"]) {
  test.describe(`with JavaScript ${mode}`, () => {
    test.use({
      javaScriptEnabled: mode !== "disabled",
      viewport: { width: 320, height: 800 },
    });
    test("navigation and the outbound fallback work", async ({ page }) => {
      if (mode === "blocked")
        await page.route("**/*.js", (route) => route.abort());
      await page.goto(`${base}/`);
      await expect(
        page.getByRole("button", { name: "Open menu" }),
      ).toBeHidden();
      await expect(
        page.getByRole("button", { name: "Search docs" }),
      ).toBeHidden();
      for (const button of await page.locator(".site-footer [data-cc]").all()) {
        await expect(button).toBeDisabled();
      }
      await page.getByRole("link", { name: "See outbound traffic" }).click();
      await expect(page.locator("#outbound-traffic")).toBeInViewport();
      await page
        .getByRole("navigation", { name: "Main navigation" })
        .getByText("Why Nektar")
        .click();
      await expect(page).toHaveURL(`${base}/why/`);
      await page.goto(`${base}/docs/quick-start/`);
      const copy = page.locator(".snippet .copy").first();
      await expect(copy).toBeAttached();
      await expect(copy).toBeHidden();
    });
  });
}
