export const documentationPath = "/docs/";

// The sidebar, pagination and search dialog share one reading order.
export const sections = [
  {
    label: "Get started",
    items: ["docs", "docs/quick-start", "docs/architecture"],
  },
  {
    label: "Installation",
    items: ["docs/requirements", "docs/aws", "docs/cilium", "docs/install"],
  },
  {
    label: "Guides",
    items: [
      "docs/gateway",
      "docs/services",
      "docs/verify",
      "docs/placement",
      "docs/routing",
      "docs/access",
    ],
  },
  {
    label: "Operations",
    items: [
      "docs/monitor",
      "docs/maintenance",
      "docs/upgrade",
      "docs/uninstall",
    ],
  },
  {
    label: "Reference",
    items: [
      "docs/helm",
      "docs/gateway-api",
      "docs/tunnel",
      "docs/leases",
      "docs/glossary",
    ],
  },
  {
    label: "Troubleshooting",
    items: ["docs/troubleshooting", "docs/recovery"],
  },
  {
    label: "Development",
    items: ["docs/development", "docs/testing", "docs/aws-acceptance"],
  },
];

export const chapters = sections.flatMap(({ label, items }) =>
  items.map((id) => ({ label, id })),
);
