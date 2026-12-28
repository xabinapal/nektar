import { documentationPath } from "../../src/data/documentation.ts";
import { base, expect, expectNoticeInView, test } from "./site-fixture";

test("documentation and website share consent preferences @subpath", async ({
  page,
}) => {
  await page.goto(`${base}/`);
  await page
    .getByRole("region", { name: "Cookie preferences" })
    .getByRole("button", { name: "Reject optional" })
    .click();
  const footer = page.locator('.site-footer [data-cc="show-preferencesModal"]');
  const dialog = page.getByRole("dialog");
  const analytics = dialog.locator('input[value="analytics"]');
  const save = dialog.locator('[data-role="save"]');
  await footer.click();
  await analytics.check();
  await page.keyboard.press("Control+k");
  await expect(page.locator(".site-search-dialog")).not.toHaveAttribute("open");
  await expect(analytics).toBeChecked();
  await save.click();
  await page.goto(`${base}${documentationPath}`);
  await footer.click();
  await expect(analytics).toBeChecked();
  await analytics.uncheck();
  const reloaded = page.waitForEvent("load");
  await save.click();
  await reloaded;
  await page.goto(`${base}/`);
  await footer.click();
  await expect(analytics).not.toBeChecked();
});

test("documentation navigation keeps the cookie notice in view", async ({
  page,
}) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.emulateMedia({ reducedMotion: "reduce" });
  await page.goto(`${base}${documentationPath}`);
  const host = page.locator("[data-cookie-consent]");
  const banner = host.locator('[role="region"]');
  await expectNoticeInView(banner);
  await page.getByRole("button", { name: "Search docs" }).click();
  await expect(page.getByRole("searchbox")).toBeVisible();
  await expectNoticeInView(banner, page.locator(".site-search-dialog"));
  await page.keyboard.press("Escape");
  await expectNoticeInView(banner);

  const browse = page.getByRole("button", { name: "Browse documentation" });
  await browse.click();
  await expect(page.locator("#guide")).toBeVisible();
  await expectNoticeInView(banner);
  await browse.click();
  await expect(page.locator("#guide")).toBeHidden();
  await expectNoticeInView(banner);

  await page.setViewportSize({ width: 900, height: 420 });
  await page
    .locator(".reader")
    .evaluate((el) => el.scrollIntoView({ behavior: "instant" }));
  await expectNoticeInView(banner, page.locator(".chapters"));
});
