import AxeBuilder from "@axe-core/playwright";
import { base, expect, localPages, test } from "./site-fixture";

test("Markdown and llms.txt open as UTF-8 @subpath", async ({ page }) => {
  for (const file of ["index.md", "llms.txt"]) {
    const response = await page.goto(`${base}/${file}`);
    expect(response?.status(), file).toBe(200);
    expect(await page.evaluate(() => document.characterSet), file).toBe(
      "UTF-8",
    );
  }
});

for (const width of [320, 1440]) {
  for (const route of [...new Set([...localPages, "/404.html"])]) {
    test(`${route} is accessible and reflows at ${width}px`, async ({
      page,
    }) => {
      await page.setViewportSize({ width, height: 900 });
      await page.emulateMedia({
        reducedMotion: "reduce",
        colorScheme: width === 320 ? "dark" : "light",
      });
      await page.goto(`${base}${route}`);
      const results = await new AxeBuilder({ page })
        .withTags(["wcag2a", "wcag2aa", "wcag21a", "wcag21aa", "wcag22aa"])
        .analyze();
      expect(results.violations).toEqual([]);
      expect(
        await page.evaluate(
          () => globalThis.document.documentElement.scrollWidth,
        ),
      ).toBeLessThanOrEqual(width);
    });
  }
}

test("the first header link receives focus and missing pages return 404 @subpath", async ({
  page,
}) => {
  const home = await page.goto(`${base}/`);
  expect(home?.status()).toBe(200);
  await page.keyboard.press("Tab");
  await expect(
    page.getByRole("banner").getByRole("link").first(),
  ).toBeFocused();
  const missing = await page.goto(`${base}/missing-page`);
  expect(missing?.status()).toBe(404);
  await expect(page.locator("main h1")).toBeVisible();
  await expect(page.locator('meta[name="robots"]')).toHaveAttribute(
    "content",
    "noindex,follow",
  );
});
