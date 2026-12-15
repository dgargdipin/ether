/** Window event that opens Ask Ether with a question and sends it. */
export const ASK_ETHER_EVENT = "ether:ask-ether";

export interface AskEtherDetail {
  prompt: string;
}

/** Opens the Ask Ether drawer on a new conversation and sends prompt. */
export function askEther(prompt: string): void {
  window.dispatchEvent(new CustomEvent<AskEtherDetail>(ASK_ETHER_EVENT, { detail: { prompt } }));
}
