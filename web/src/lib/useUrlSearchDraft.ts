import { useCallback, useId, useLayoutEffect, useRef, useState } from "react";
import { useLocation, useNavigationType, type NavigateOptions } from "react-router-dom";

type Publish = (value: string, options: NavigateOptions) => void;
type SearchEdit = { id: string; revision: number; value: string };

/** Keep input edits urgent while React Router commits URL replacements in a transition. */
export function useUrlSearchDraft(urlValue: string, publish: Publish, delay = 0) {
  const { key, state } = useLocation();
  const navigation = useNavigationType();
  const id = useId();
  const [draft, setDraft] = useState(urlValue);
  const revision = useRef(0);
  const timer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const committed = useRef({ key, urlValue, state, publish });

  useLayoutEffect(() => {
    const previous = committed.current;
    committed.current = { key, urlValue, state, publish };
    if (previous.key === key && previous.urlValue === urlValue) return;

    const edit = (state as { etherSearchEdit?: SearchEdit } | null)?.etherSearchEdit;
    // History traversal always restores the URL, including entries created by this input.
    if (navigation !== "POP" && edit?.id === id && edit.value === urlValue) {
      if (edit.revision < revision.current) return;
    }
    clearTimeout(timer.current);
    setDraft(urlValue);
  }, [id, key, navigation, publish, state, urlValue]);

  useLayoutEffect(() => () => clearTimeout(timer.current), []);

  const change = useCallback(
    (value: string, immediate = false) => {
      setDraft(value);
      const edit: SearchEdit = { id, revision: ++revision.current, value };
      clearTimeout(timer.current);
      const replace = () => {
        const { state, publish } = committed.current;
        publish(value, {
          replace: true,
          preventScrollReset: true,
          state: { ...state, etherSearchEdit: edit },
        });
      };
      if (delay && !immediate) timer.current = setTimeout(replace, delay);
      else replace();
    },
    [delay, id],
  );

  return [draft, change] as const;
}
