import { Avatar } from "@braedonsaunders/appkit-ui";
import { useEffect, useEffectEvent, useState, type ComponentProps } from "react";
import { consoleImage, consoleImageNeedsFetch } from "../lib/api";

export function useConsoleImageURL(src?: string | null, onError?: () => void): string | undefined {
  const reportFailure = useEffectEvent(() => onError?.());
  const needsFetch = consoleImageNeedsFetch(src);
  const [resolved, setResolved] = useState<{ src: string; url: string }>();
  useEffect(() => {
    if (!src || !needsFetch) return;
    const controller = new AbortController();
    let url: string | undefined;
    void consoleImage(src, controller.signal)
      .then((response) => response.blob())
      .then((blob) => {
        if (controller.signal.aborted) return;
        url = URL.createObjectURL(blob);
        setResolved({ src, url });
      })
      .catch(() => {
        if (!controller.signal.aborted) reportFailure();
      });
    return () => {
      controller.abort();
      if (url) URL.revokeObjectURL(url);
    };
  }, [src, needsFetch]);
  if (!needsFetch) return src || undefined;
  return resolved?.src === src ? resolved?.url : undefined;
}

export function ConsoleImage({
  src,
  onError,
  onUnavailable,
  ...props
}: ComponentProps<"img"> & { onUnavailable?: () => void }) {
  const resolved = useConsoleImageURL(src, onUnavailable);
  if (!resolved) return null;
  return <img {...props} src={resolved} onError={onError} />;
}

export function ConsoleAvatar({ src, ...props }: ComponentProps<typeof Avatar>) {
  return <Avatar {...props} src={useConsoleImageURL(src)} />;
}
