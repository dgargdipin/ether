import { useCallback, useRef, useState } from "react";
import { ApiError } from "../../lib/api";
import { fetchAgentMessages, type AgentMessagesPage } from "./agentApi";

interface ConversationPages extends AgentMessagesPage {
  generation: number;
  panelEpoch: number;
  refresh: number;
}

type PageUpdate =
  | { type: "select"; page?: AgentMessagesPage }
  | { type: "invalidate" }
  | { type: "older"; generation: number; before: string; page: AgentMessagesPage }
  | {
      type: "refresh";
      generation: number;
      request: number;
      page: AgentMessagesPage;
      staleBefore?: string;
    };

const emptyPage: AgentMessagesPage = { messages: [], hasOlder: false, running: false };

function reducePages(current: ConversationPages, update: PageUpdate): ConversationPages {
  if (update.type === "select") {
    return {
      ...(update.page ?? emptyPage),
      generation: current.generation + 1,
      panelEpoch: current.panelEpoch + 1,
      refresh: 0,
    };
  }
  if (update.type === "invalidate") return { ...current, generation: current.generation + 1 };
  if (update.generation !== current.generation) return current;

  const { page } = update;
  if (update.type === "older") {
    if (!current.hasOlder || current.messages[0]?.id !== update.before) return current;
    const known = new Set(current.messages.map((message) => message.id));
    return {
      ...current,
      messages: [...page.messages.filter((message) => !known.has(message.id)), ...current.messages],
      hasOlder: page.hasOlder,
    };
  }

  if (update.request < current.refresh) return current;
  if (update.staleBefore !== undefined) {
    if (current.messages[0]?.id !== update.staleBefore || !current.hasOlder) return current;
    return {
      ...current,
      ...page,
      panelEpoch: current.panelEpoch + 1,
      refresh: update.request,
    };
  }

  const first = current.messages.findIndex((message) => message.id === page.messages[0]?.id);
  const tailIds = new Set(page.messages.map((message) => message.id));
  const overlap = current.messages.some((message) => tailIds.has(message.id));
  // An overlapping latest page owns the tail. Keep the earlier cursor when
  // there is a prefix. If the latest page jumped ahead, reset to its cursor
  // so the owner can load the intervening pages in order.
  const prefix =
    first > 0 ? current.messages.slice(0, first).filter((message) => !tailIds.has(message.id)) : [];
  return {
    ...current,
    ...page,
    messages: prefix.length ? [...prefix, ...page.messages] : page.messages,
    hasOlder: prefix.length ? current.hasOlder : page.hasOlder,
    panelEpoch: current.panelEpoch + (current.messages.length && !overlap ? 1 : 0),
    refresh: update.request,
  };
}

export function useConversationPages() {
  const [pages, setPages] = useState<ConversationPages>({
    ...emptyPage,
    generation: 0,
    panelEpoch: 0,
    refresh: 0,
  });
  // Network callbacks need the latest cursor even before React renders it.
  const current = useRef(pages);
  const requests = useRef(0);
  const apply = useCallback((update: PageUpdate) => {
    const next = reducePages(current.current, update);
    if (next === current.current) return false;
    current.current = next;
    setPages(next);
    return true;
  }, []);

  const refresh = useCallback(
    async (id: string, generation: number, staleBefore?: string) => {
      const request = ++requests.current;
      const page = await fetchAgentMessages(id);
      if (apply({ type: "refresh", generation, request, page, staleBefore })) return page;
    },
    [apply],
  );

  const loadOlder = useCallback(
    async (id: string) => {
      const { generation, messages, hasOlder } = current.current;
      const before = messages[0]?.id;
      if (!hasOlder || !before) return;
      try {
        const page = await fetchAgentMessages(id, before);
        apply({ type: "older", generation, before, page });
      } catch (e) {
        if (generation !== current.current.generation || before !== current.current.messages[0]?.id)
          return;
        if (!(e instanceof ApiError) || e.code !== "stale_history_cursor") throw e;
        await refresh(id, generation, before);
      }
    },
    [apply, refresh],
  );

  return { pages, current, apply, loadOlder, refresh };
}
