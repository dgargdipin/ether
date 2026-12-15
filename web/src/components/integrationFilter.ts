import { createContext, useContext } from "react";

/** Live filter for the Integrations overview: the query and the group a card sits in. */
export const IntegrationFilter = createContext<{ query: string; group?: string }>({ query: "" });

const fold = (text: string) =>
  text
    .normalize("NFD")
    .replace(/\p{Diacritic}/gu, "")
    .toLowerCase();

/** Every word of the query appears somewhere in the card's text. */
export function matchesIntegrationFilter(query: string, ...text: (string | undefined)[]): boolean {
  const words = fold(query).split(/\s+/).filter(Boolean);
  if (!words.length) return true;
  const haystack = fold(text.filter(Boolean).join(" "));
  return words.every((word) => haystack.includes(word));
}

export function useIntegrationFilter() {
  return useContext(IntegrationFilter);
}
