import { documentationPath } from "../data/documentation.ts";

export const site = {
  origin: "https://nektar.dvzr.io",
  repository: "https://github.com/dvzrio/nektar",
  name: "Nektar",
  shortName: "Nektar",
  description:
    "Nektar connects your Kubernetes cluster to AWS Transit Gateway. Reach each published Service by its private IP without a dedicated load balancer.",
  language: "en",
  locale: "en_US",
  themeColor: "#41b0aa",
  backgroundColor: "#fffbea",
  menuLabel: "Menu",
  skipLinkLabel: "Skip to content",
  navigation: [
    { label: "Overview", path: "/" },
    { label: "Why Nektar", path: "/why/" },
    { label: "Documentation", path: documentationPath },
  ],
  navigationGroups: [] as {
    id: string;
    label: string;
    items: { label: string; path: string }[];
  }[],
} as const;

export function fullPageTitle(title?: string) {
  return title ? `${title} | ${site.name}` : site.name;
}
