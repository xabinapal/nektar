export const documentationPath = "/docs/";

// The sidebar, pagination and search dialog share one reading order.
export const sections = [
  {
    label: "Get started",
    items: ["docs", "docs/quick-start", "docs/architecture"],
  },
  {
    label: "Configure",
    items: ["docs/gateway", "docs/services"],
  },
  {
    label: "Operate",
    items: ["docs/troubleshooting"],
  },
  {
    label: "Reference",
    items: ["docs/tunnel"],
  },
];

export const chapters = sections.flatMap(({ label, items }) =>
  items.map((id) => ({ label, id })),
);
