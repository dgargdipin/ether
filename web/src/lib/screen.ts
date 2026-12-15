import { t } from "../i18n";
import { isPlainObject } from "./format";

export type ScreenSize = { width: number; height: number };

export function readScreen(value: unknown): ScreenSize | undefined {
  if (!isPlainObject(value)) return;
  const { width, height } = value;
  if (typeof width === "number" && typeof height === "number" && width > 0 && height > 0)
    return { width, height };
}

export function screenLabel(screen: ScreenSize): string {
  return t("Screen {width}×{height}", { width: screen.width, height: screen.height });
}
