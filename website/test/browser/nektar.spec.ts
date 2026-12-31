import { parse } from "yaml";
import { base, expect, test } from "./site-fixture";

test("packet direction changes the steps and their descriptions even with motion reduced", async ({
  page,
}) => {
  await page.emulateMedia({ reducedMotion: "reduce" });
  await page.goto(`${base}/`);
  const names = page.locator("#how h3");
  const descriptions = page.locator("#how li p:visible");
  const inbound = await descriptions.allTextContents();
  const order = ["AWS Transit Gateway", "Nektar", "Cilium"];
  await expect(names).toHaveText(order);
  await expect(page.locator(".bee")).toHaveCSS("animation-name", "none");
  const outbound = page.getByRole("button", { name: "Outbound" });
  await outbound.press("Enter");
  await expect(outbound).toHaveAttribute("aria-pressed", "true");
  await expect(names).toHaveText(order.toReversed());
  await expect(descriptions).toHaveCount(3);
  for (const text of await descriptions.allTextContents())
    expect(inbound).not.toContain(text);
  await page.getByRole("button", { name: "Inbound" }).click();
  await expect(names).toHaveText(order);
  await expect(descriptions).toHaveText(inbound);
});

test("snippets support copying, selection and keyboard scrolling on overflow", async ({
  page,
  context,
}) => {
  await context.grantPermissions(["clipboard-read", "clipboard-write"]);
  await page.goto(`${base}/docs/quick-start/`);
  const copy = page.getByRole("button", { name: "Copy code" });
  const last = page.locator("pre code").last();
  await copy.last().press("Enter");
  await expect(copy.last()).toHaveText("Copied!");
  expect(await page.evaluate(() => navigator.clipboard.readText())).toBe(
    await last.textContent(),
  );
  await page.keyboard.press("Tab");
  await expect(page.locator('main a[href="#next-steps"]')).toBeFocused();
  await page.keyboard.press("Tab");
  await expect(
    page
      .getByRole("main")
      .getByRole("link", { name: "Publish an existing Service" }),
  ).toBeFocused();
  await page.goto(`${base}/docs/gateway/`);
  await page.setViewportSize({ width: 320, height: 900 });
  await copy.last().press("Tab");
  const command = page.locator("pre").last();
  await expect(command).toBeFocused();
  await page.keyboard.press("ArrowRight");
  await expect
    .poll(() => command.evaluate((el) => el.scrollLeft))
    .toBeGreaterThan(0);
  await page.evaluate(() =>
    Object.defineProperty(navigator, "clipboard", { value: undefined }),
  );
  const manifest = page
    .locator(".snippet")
    .filter({ hasText: "kind: NektarGateway" });
  const select = manifest.getByRole("button", { name: "Copy code" });
  await select.click();
  await expect(select).toHaveText("Selected");
  const selected = await page.evaluate(() => window.getSelection()?.toString());
  expect(selected).toBe(await manifest.locator("pre code").textContent());
  expect(
    parse(selected ?? "").spec.aws.transitGatewayConnect.transitGatewayID,
  ).toMatch(/^tgw-/);
});
