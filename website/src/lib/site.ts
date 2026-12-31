import { documentationPath } from "../data/documentation.ts";

export const site = {
  origin: "https://nektar.dvzr.io",
  repository: "https://github.com/dvzrio/nektar",
  name: "Nektar",
  shortName: "Nektar",
  description:
    "Nektar routes traffic from your private AWS networks to Kubernetes Services at their cluster IPs, without a load balancer per Service.",
  language: "en",
  locale: "en_US",
  themeColor: "#41b0aa",
  backgroundColor: "#fffbea",
  navigation: [
    { label: "Overview", path: "/" },
    { label: "Why Nektar", path: "/why/" },
    { label: "Documentation", path: documentationPath },
  ],
} as const;

export function fullPageTitle(title?: string) {
  return title ? `${title} | ${site.name}` : site.name;
}
