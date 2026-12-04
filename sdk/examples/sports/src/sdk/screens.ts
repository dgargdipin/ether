// Vendored from sdk/typescript/src/screens.ts for the hosted plugin compiler.
export interface LinkEnvelope { $link: string }

/** An https page; Vela offers it on phones and the web, never on TV. */
export function link(url: string): LinkEnvelope {
  return { $link: url };
}
