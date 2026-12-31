import {
  chapters,
  documentationPath as docs,
} from "../../src/data/documentation.ts";
import { base, expect, test } from "./site-fixture";

// Headless Chromium hides the scrollbar that would otherwise move the page.
test.use({ launchOptions: { ignoreDefaultArgs: ["--hide-scrollbars"] } });

test("documentation starts at the first header link", async ({ page }) => {
  await page.goto(`${base}${docs}`);
  await page.keyboard.press("Tab");
  await expect(
    page.getByRole("banner").getByRole("link").first(),
  ).toBeFocused();
});

test("short pages and keyboard search preserve the page layout", async ({
  page,
}) => {
  await page.setViewportSize({ width: 1440, height: 1000 });
  await page.goto(`${base}/404.html`);
  expect(
    await page.evaluate(
      () => document.documentElement.scrollHeight <= innerHeight,
    ),
  ).toBe(true);
  const logo = page
    .getByRole("banner")
    .getByRole("link", { name: "Nektar home" });
  const position = await logo.boundingBox();
  await page.goto(`${base}${docs}`);
  expect(await logo.boundingBox()).toEqual(position);
  const search = page.getByRole("button", { name: /Search docs/ });
  await expect(search).toBeEnabled();
  await search.focus();
  await page.evaluate(() => window.scrollTo({ top: 250, behavior: "instant" }));
  const article = page.locator("main");
  const before = await article.boundingBox();
  await page.keyboard.press("Enter");
  const dialog = page.getByRole("dialog", { name: "Search documentation" });
  await expect(dialog).toBeVisible();
  expect(await page.evaluate(() => window.scrollY)).toBe(250);
  expect(await article.boundingBox()).toEqual(before);
  await expect(page.locator("html")).toHaveCSS("overflow-y", "hidden");
  await page.mouse.move(8, 200);
  await page.mouse.wheel(0, 160);
  await page.keyboard.press("Escape");
  await expect(dialog).not.toBeVisible();
  await expect(search).toBeFocused();
  await expect.poll(() => page.evaluate(() => window.scrollY)).toBe(250);
  expect(await article.boundingBox()).toEqual(before);
});

test("sidebars fit below the header and keep a stable width", async ({
  page,
}) => {
  await page.setViewportSize({ width: 1280, height: 360 });
  await page.goto(`${base}/docs/troubleshooting/`);
  const chapters = page.getByRole("navigation", { name: "Documentation" });
  const contents = page.getByRole("navigation", { name: "On this page" });
  await expect(chapters).toBeInViewport({ ratio: 1 });
  await expect(contents).toBeInViewport({ ratio: 1 });

  const height = () => chapters.evaluate((nav) => nav.clientHeight);
  const widths = () =>
    chapters
      .or(contents)
      .evaluateAll((navs) => navs.map((nav) => nav.clientWidth));
  const initialHeight = await height();
  const initialWidths = await widths();
  await page.evaluate(() => window.scrollTo({ top: 300, behavior: "instant" }));
  await expect.poll(height).toBeGreaterThan(initialHeight);
  await page.setViewportSize({ width: 1280, height: 1080 });
  await page.evaluate(() =>
    window.scrollTo({
      top: document.documentElement.scrollHeight,
      behavior: "instant",
    }),
  );
  await expect(page.getByRole("contentinfo")).toBeInViewport();
  const top = await page
    .getByRole("contentinfo")
    .evaluate((footer) => footer.getBoundingClientRect().top);
  for (const rail of [chapters, contents]) {
    expect(
      await rail.evaluate((nav) => nav.getBoundingClientRect().bottom),
    ).toBeLessThanOrEqual(top + 1);
  }
  expect(await widths()).toEqual(initialWidths);
});

test("search keeps all matches from the latest query", async ({ page }) => {
  await page.route("**/pagefind/pagefind.js", (route) =>
    route.fulfill({
      contentType: "text/javascript",
      body: `
        export async function search(query, options) {
          if (query === 'old') {
            window.oldSearchStarted = true;
            await new Promise(resolve => { window.finishOldSearch = resolve; });
            setTimeout(() => { window.oldSearchSettled = true; }, 0);
            return { results: [] };
          }
          window.searchFilter = options?.filters?.section;
          return { results: Array.from({ length: 12 }, (_, i) => ({
            data: async () => ({
              url: '${base}${docs}' + i, meta: { title: 'Chapter ' + i }, excerpt: 'Match'
            })
          })) };
        }
      `,
    }),
  );
  await page.goto(`${base}/`);
  await page.getByRole("button", { name: "Search docs" }).click();
  const search = page.getByRole("searchbox", { name: "Search terms" });
  await search.fill("old");
  await page.waitForFunction(() => Reflect.get(window, "oldSearchStarted"));
  await search.fill("new");
  await expect(page.getByRole("link", { name: "Chapter 11" })).toBeVisible();
  await page.evaluate(() =>
    (Reflect.get(window, "finishOldSearch") as () => void)(),
  );
  await page.waitForFunction(() => Reflect.get(window, "oldSearchSettled"));
  await expect(page.locator(".search-status")).toHaveText("12 results found.");
  expect(await page.evaluate(() => Reflect.get(window, "searchFilter"))).toBe(
    "documentation",
  );
});

test("the chapter list and next and previous links follow the same order", async ({
  page,
}) => {
  await page.goto(`${base}/docs/quick-start/`);
  const nav = page.getByRole("navigation", {
    name: "Documentation",
    exact: true,
  });
  expect(
    await nav
      .locator("a")
      .evaluateAll((links) => links.map((a) => a.getAttribute("href"))),
  ).toEqual(chapters.map(({ id }) => `${base}/${id}/`));
  await expect(nav.locator('[aria-current="page"]')).toHaveText("Quick start");
  const turns = page.getByRole("navigation", { name: "Adjacent chapters" });
  await turns.getByRole("link", { name: /Previous/ }).click();
  await expect(page.getByRole("heading", { level: 1 })).toHaveText(
    "Nektar overview",
  );
  await turns.getByRole("link", { name: /Next/ }).click();
  await expect(page).toHaveURL(`${base}/docs/quick-start/`);
  const sections = page.getByRole("navigation", { name: "On this page" });
  const end = sections.getByRole("link", { name: "Next steps" });
  await end.click();
  await expect(page.locator("#next-steps")).toBeInViewport();
  await expect(end).toHaveAttribute("aria-current", "location");
  await page.setViewportSize({ width: 1440, height: 3600 });
  const second = sections.getByRole("link").nth(1);
  await second.click();
  await expect(second).toHaveAttribute("aria-current", "location");
});

test("search opens a matching section and restores chapters on clear @subpath", async ({
  page,
}) => {
  await page.goto(`${base}/`);
  await page.keyboard.press("Control+k");
  const dialog = page.getByRole("dialog", { name: "Search documentation" });
  await expect(dialog.getByRole("link")).toHaveCount(chapters.length);
  const query = dialog.getByRole("searchbox", { name: "Search terms" });
  const clear = dialog.getByRole("button", { name: "Clear search" });
  await expect(clear).toBeHidden();
  await query.fill("check prerequisites");
  const match = dialog.locator(
    `a[href="${base}/docs/quick-start/#check-prerequisites"]`,
  );
  await expect(match).toBeVisible();
  await query.press("ArrowDown");
  await expect(dialog.getByRole("link").first()).toBeFocused();
  await match.press("Enter");
  await expect(page.locator("#check-prerequisites")).toBeInViewport();
  await page.keyboard.press("Control+k");
  await expect(query).toHaveValue("");
  await query.fill('"zqxvjklmp"');
  await expect(dialog.getByRole("status")).toContainText("No results");
  await expect(dialog.getByRole("link")).toHaveCount(0);
  await clear.click();
  await expect(query).toHaveValue("");
  await expect(query).toBeFocused();
  await expect(clear).toBeHidden();
  await expect(dialog.getByRole("status")).toHaveText("Browse documentation");
  await expect(dialog.getByRole("link")).toHaveCount(chapters.length);
  await dialog.getByRole("button", { name: "Close search" }).click();
  await expect(dialog).not.toBeVisible();
});

test("search opens the matching API field", async ({ page }) => {
  await page.goto(`${base}/`);
  await page.keyboard.press("Control+k");
  const field = "spec.bgp.remoteASN";
  const dialog = page.getByRole("dialog");
  await dialog.getByRole("searchbox").fill(field);
  await dialog.getByRole("link", { name: field }).click();
  await expect(page.getByText(field, { exact: true })).toBeInViewport();
});

test("a missing search index leaves the chapter links usable", async ({
  page,
}) => {
  await page.route("**/pagefind/pagefind.js", (route) => route.abort());
  await page.goto(`${base}/`);
  await page.keyboard.press("Control+k");
  const dialog = page.getByRole("dialog");
  await dialog.getByRole("searchbox").fill("tunnel");
  await expect(dialog.getByRole("status")).toContainText("unavailable");
  await dialog.getByText("Architecture").click();
  await expect(page).toHaveURL(`${base}/docs/architecture/`);
});
