import type { ReactNode } from "react";
import debridlink from "../../assets/brands/debridlink.svg?no-inline";
import stremio from "../../assets/brands/stremio.svg?no-inline";
import torrin from "../../assets/brands/torrin.png?no-inline";

/**
 * Vendored Simple Icons marks, same treatment as integration-brands.
 * The caller passes the mark; nothing is fetched at runtime.
 */
function BrandMark({ src, color }: { src: string; color: string }) {
  return (
    <span
      aria-hidden
      className="block size-7 bg-current"
      style={{
        color,
        maskImage: `url("${src}")`,
        maskPosition: "center",
        maskSize: "contain",
        maskRepeat: "no-repeat",
        WebkitMaskImage: `url("${src}")`,
        WebkitMaskPosition: "center",
        WebkitMaskSize: "contain",
        WebkitMaskRepeat: "no-repeat",
      }}
    />
  );
}

function DebridLinkMark() {
  return <BrandMark src={debridlink} color="#264E70" />;
}

export function StremioMark() {
  return <BrandMark src={stremio} color="#685CEE" />;
}

/** The service's mark, when available. */
export function debridMark(kind: string): ReactNode | null {
  if (kind === "debridlink") return <DebridLinkMark />;
  if (kind === "torrin") return <img src={torrin} alt="" className="block size-7 object-contain" />;
  return null;
}
