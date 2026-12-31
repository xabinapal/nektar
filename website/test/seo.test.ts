import assert from "node:assert/strict";
import test from "node:test";
import { breadcrumbLd, serializeJsonLd } from "../src/lib/seo.ts";

test("structured data preserves breadcrumb order and links", () => {
  const data = breadcrumbLd(
    [
      { name: "Home", path: "/" },
      { name: "Features", path: "/features/" },
      { name: "External", path: "https://docs.example.org/guide/" },
      { name: "Protocol-relative", path: "//example.org/reference/" },
    ],
    "https://example.test",
    "/project/",
  );
  assert.deepEqual(
    data.itemListElement.map((item) => [item.position, item.item]),
    [
      [1, "https://example.test/project/"],
      [2, "https://example.test/project/features/"],
      [3, "https://docs.example.org/guide/"],
      [4, "https://example.org/reference/"],
    ],
  );
});

test("JSON-LD preserves text without closing the script element", () => {
  const data = { name: "</script><script>unexpected</script>" };
  const text = serializeJsonLd(data);
  assert.ok(!text.includes("<"));
  assert.deepEqual(JSON.parse(text), data);
});
