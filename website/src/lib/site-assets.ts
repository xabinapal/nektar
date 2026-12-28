import source from "../assets/og-image.png";
import mono from "../assets/fonts/jetbrains-mono-latin-wght-normal.woff2?url";
import { documentationPath } from "../data/documentation";

export const socialImage = {
  src: source.src,
  width: source.width,
  height: source.height,
  type: "image/png",
  alt: "The Nektar bee in rainbow goggles flying past a honeycomb",
} as const;

// Only the packet examples and guides use the external monospace face.
export function fontPreloads(
  path: string,
  _structuredData: object[],
): readonly string[] {
  return path === "/" || path.startsWith(documentationPath) ? [mono] : [];
}
