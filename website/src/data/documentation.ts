export const documentationPath = "/docs/";

// The sidebar, pagination and search dialog share one reading order.
export const sections = [
  {
    label: "Get started",
    items: ["docs", "docs/quick-start", "docs/architecture"],
  },
  {
    label: "Install",
    items: [
      "docs/requirements",
      "docs/aws",
      "docs/cilium",
      "docs/permissions",
      "docs/install",
    ],
  },
  {
    label: "Configure",
    items: ["docs/gateway", "docs/services", "docs/placement", "docs/routing"],
  },
  {
    label: "Operate",
    items: [
      "docs/verify",
      "docs/monitor",
      "docs/access",
      "docs/troubleshooting",
      "docs/recovery",
      "docs/maintenance",
    ],
  },
  {
    label: "Reference",
    items: [
      "docs/gateway-api",
      "docs/tunnel",
      "docs/leases",
      "docs/helm",
      "docs/glossary",
    ],
  },
  {
    label: "Development",
    items: [
      "docs/development",
      "docs/first-test",
      "docs/testing",
      "docs/aws-acceptance",
      "docs/releases",
    ],
  },
];

export const chapters = sections.flatMap(({ label, items }) =>
  items.map((id) => ({ label, id })),
);
