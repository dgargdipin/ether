import { useState, type ReactNode } from "react";
import { useConsoleImageURL } from "./ConsoleImage";

export function PluginIcon({
  src,
  fallback,
  size,
  className,
}: {
  src?: string;
  fallback: ReactNode;
  size?: number;
  className: string;
}) {
  const validSrc = src && /^(https?:|data:image\/|\/)/i.test(src) ? src : undefined;
  const [failed, setFailed] = useState<string>();
  const resolved = useConsoleImageURL(validSrc);

  if (!resolved || failed === validSrc) return fallback;
  return (
    <img
      src={resolved}
      alt=""
      aria-hidden
      width={size}
      height={size}
      className={className}
      onError={() => setFailed(validSrc)}
    />
  );
}
